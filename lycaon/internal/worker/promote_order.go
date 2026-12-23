package worker

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromotePathOrder is per-path merge ordering relative to pending sibling overlays.
type PromotePathOrder struct {
	Path             string
	Order            api.WorkerPromoteOrderKind
	PromoteAfter     []string
	BlockedBy        []string
	PromoteOrderNote string
}

func (s *MergeService) pendingOverlayByID(ctx context.Context, sessionID, jobID string) *api.WorkerTask {
	if s == nil || s.Sessions == nil {
		return nil
	}
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, sessionID)
	if err != nil {
		return nil
	}
	jobID = strings.TrimSpace(jobID)
	for _, task := range tasks {
		if task.ID == jobID {
			cp := task
			return &cp
		}
	}
	return nil
}

func siblingVerdictForPath(ctx context.Context, svc *MergeService, task *api.WorkerTask, rel string) (promotePathVerdict, bool) {
	if task == nil {
		return promotePathVerdict{}, false
	}
	text, done, err := svc.openResultText(ctx, task, "")
	if err != nil {
		return promotePathVerdict{}, false
	}
	defer done()
	return text.verdict(ctx, rel), true
}

// apart leaves out the jobs whose changes task already carries: the results it
// builds on, and other rounds of its own worker.
func (s *MergeService) apart(ctx context.Context, task *api.WorkerTask, jobIDs []string) []string {
	carried := map[string]bool{task.ID: true}
	for at := task; at != nil && s.Queue != nil; {
		base := strings.TrimSpace(at.EffectiveScope().BaseOverlayID)
		if base == "" || carried[base] {
			break
		}
		carried[base] = true
		at, _ = s.Queue.Get(base)
	}
	worker := s.workerOf(ctx, task.ID)
	return slices.DeleteFunc(slices.Clone(jobIDs), func(id string) bool {
		return carried[id] || worker != "" && s.workerOf(ctx, id) == worker
	})
}

// workerOf names the worker a job was a round of, or is empty.
func (s *MergeService) workerOf(ctx context.Context, jobID string) string {
	if s.Names == nil {
		return ""
	}
	names, ok, err := s.Names.NamesByJob(ctx, jobID)
	if err != nil || !ok {
		return ""
	}
	return names.Worker
}

func computePathPromoteOrder(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	rel string,
	text resultText,
	verdict promotePathVerdict,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	siblingIDs = idset.UnionSorted(nil, siblingIDs)
	if len(siblingIDs) == 0 {
		return out
	}
	branch, present, err := text.left(rel)
	if err != nil || !present {
		return tierAPathOrder(rel, siblingIDs)
	}

	if verdict.isConflict {
		return simulateCleanAfter(ctx, svc, sessionID, task, rel, text, branch, siblingIDs)
	}
	if verdict.noop {
		return out
	}

	var blockedBy []string
	inconclusive := false
	for _, sibID := range siblingIDs {
		sibTask := svc.pendingOverlayByID(ctx, sessionID, sibID)
		sibVerdict, ok := siblingVerdictForPath(ctx, svc, sibTask, rel)
		if !ok {
			inconclusive = true
			continue
		}
		if sibVerdict.noop {
			continue
		}
		if sibVerdict.isConflict {
			inconclusive = true
			continue
		}
		after := assessPromotePathWithContent(ctx, sibVerdict.merged, branch, rel, text, true, true)
		if after.isConflict {
			blockedBy = append(blockedBy, sibID)
		}
	}
	blockedBy = idset.UnionSorted(nil, blockedBy)
	if len(blockedBy) > 0 {
		out.Order = api.WorkerPromoteOrderCleanIfFirst
		out.BlockedBy = blockedBy
		out.PromoteOrderNote = "clean vs current primary; promote before the results in blocked_by or re-preview after they land"
		return out
	}
	if inconclusive {
		return tierAPathOrder(rel, siblingIDs)
	}
	out.PromoteOrderNote = "clean vs current primary; sibling order does not change outcome"
	return out
}

func tierAPathOrder(rel string, siblingIDs []string) PromotePathOrder {
	return PromotePathOrder{
		Path:             rel,
		Order:            api.WorkerPromoteOrderSequential,
		PromoteAfter:     append([]string(nil), siblingIDs...),
		PromoteOrderNote: fmt.Sprintf("shares `%s` with pending siblings — promote sequentially and re-preview after each landing", rel),
	}
}

func simulateCleanAfter(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	rel string,
	text baseText,
	branch string,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	simulated, err := projectText(PromoteRootsForTask(task, svc.taskRootRefs(ctx, task)), task, rel)
	if err != nil {
		return out
	}
	var promoteAfter []string
	for _, sibID := range siblingIDs {
		sibTask := svc.pendingOverlayByID(ctx, sessionID, sibID)
		sibVerdict, ok := siblingVerdictForPath(ctx, svc, sibTask, rel)
		if !ok || sibVerdict.noop || sibVerdict.isConflict {
			continue
		}
		simulated = sibVerdict.merged
		promoteAfter = append(promoteAfter, sibID)
	}
	if len(promoteAfter) == 0 {
		return out
	}
	after := assessPromotePathWithContent(ctx, simulated, branch, rel, text, true, true)
	if after.isConflict || after.noop {
		return out
	}
	out.Order = api.WorkerPromoteOrderCleanAfter
	out.PromoteAfter = idset.UnionSorted(nil, promoteAfter)
	out.PromoteOrderNote = "conflict vs current primary; clean once the results in promote_after land"
	return out
}

func enrichAssessmentPromoteOrders(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	assessment *PromoteAssessment,
) {
	if assessment == nil || task == nil || svc == nil {
		return
	}
	text, done, err := svc.openResultText(ctx, task, assessment.checkpointID)
	if err != nil {
		slog.WarnContext(ctx, "read a result to order its landing", "job_id", task.ID, "error", err)
		return
	}
	defer done()
	assessment.PathOrders = nil

	addOrder := func(rel string, siblings []string, verdict func() promotePathVerdict) {
		if siblings = svc.apart(ctx, task, siblings); len(siblings) > 0 {
			assessment.PathOrders = append(assessment.PathOrders, computePathPromoteOrder(ctx, svc, sessionID, task, rel, text, verdict(), siblings))
		}
	}
	for _, rel := range assessment.CleanPaths {
		addOrder(rel, svc.overlapJobsForPath(ctx, sessionID, rel, task.ID), func() promotePathVerdict { return text.verdict(ctx, rel) })
	}
	for _, c := range assessment.Conflicts {
		siblings := c.OverlapJobIDs
		if len(siblings) == 0 {
			siblings = svc.overlapJobsForPath(ctx, sessionID, c.Path, task.ID)
		}
		addOrder(c.Path, siblings, func() promotePathVerdict { return promotePathVerdict{isConflict: true, conflict: c} })
	}
}

func pathOrderByPath(orders []PromotePathOrder) map[string]PromotePathOrder {
	out := map[string]PromotePathOrder{}
	for _, row := range orders {
		if row.Path == "" {
			continue
		}
		out[row.Path] = row
	}
	return out
}

func aggregateOverlayPromoteOrder(orders []PromotePathOrder) (api.WorkerPromoteOrderKind, []string, []string, string) {
	if len(orders) == 0 {
		return api.WorkerPromoteOrderIndependent, nil, nil, ""
	}
	rank := map[api.WorkerPromoteOrderKind]int{
		api.WorkerPromoteOrderIndependent:  0,
		api.WorkerPromoteOrderSequential:   1,
		api.WorkerPromoteOrderCleanAfter:   2,
		api.WorkerPromoteOrderCleanIfFirst: 3,
	}
	best := api.WorkerPromoteOrderIndependent
	var promoteAfter, blockedBy []string
	var notes []string
	for _, row := range orders {
		if rank[row.Order] > rank[best] {
			best = row.Order
		}
		promoteAfter = idset.UnionSorted(promoteAfter, row.PromoteAfter)
		blockedBy = idset.UnionSorted(blockedBy, row.BlockedBy)
		if note := strings.TrimSpace(row.PromoteOrderNote); note != "" {
			notes = append(notes, note)
		}
	}
	sort.Strings(notes)
	note := strings.Join(notes, "; ")
	if len(notes) > 2 {
		note = notes[0] + "; …"
	}
	return best, promoteAfter, blockedBy, note
}

func applyPathOrderToStatus(row api.WorkerPromotePathStatus, order PromotePathOrder) api.WorkerPromotePathStatus {
	if order.Order == "" || order.Order == api.WorkerPromoteOrderIndependent {
		if order.PromoteOrderNote != "" {
			row.PromoteOrder = order.Order
			row.PromoteOrderNote = order.PromoteOrderNote
		}
		return row
	}
	row.PromoteOrder = order.Order
	row.PromoteAfter = append([]string(nil), order.PromoteAfter...)
	row.BlockedBy = append([]string(nil), order.BlockedBy...)
	row.PromoteOrderNote = order.PromoteOrderNote
	return row
}
