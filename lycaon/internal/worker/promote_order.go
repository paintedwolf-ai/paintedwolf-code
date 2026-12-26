package worker

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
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

// Each assessment uses the same pending jobs and files for overlap and order.
type promotionSiblings struct {
	byID   map[string]*api.WorkerTask
	byPath map[string][]string
}

func (s *MergeService) promotionSiblings(ctx context.Context, sessionID, skip string) (promotionSiblings, error) {
	if s == nil || s.Sessions == nil {
		return promotionSiblings{}, nil
	}
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, sessionID)
	if err != nil {
		return promotionSiblings{}, err
	}
	out := promotionSiblings{byID: make(map[string]*api.WorkerTask), byPath: make(map[string][]string)}
	for i := range tasks {
		task := &tasks[i]
		if task.ID == skip {
			continue
		}
		roots := s.taskRootRefs(ctx, task)
		inspection, err := session.InspectOverlayChanges(ctx, task, roots, "")
		if err != nil {
			return promotionSiblings{}, fmt.Errorf("inspect pending worker %s: %w", task.ID, err)
		}
		files, err := expandOverlayPromoteFiles(PromoteRootsForTask(task, roots), inspection.Paths)
		if err != nil {
			return promotionSiblings{}, fmt.Errorf("enumerate pending worker %s: %w", task.ID, err)
		}
		out.byID[task.ID] = task
		for _, f := range files {
			out.byPath[f] = append(out.byPath[f], task.ID)
		}
	}
	return out, nil
}

func siblingVerdictForPath(ctx context.Context, svc *MergeService, task *api.WorkerTask, rel string) (promotePathVerdict, bool) {
	if task == nil {
		return promotePathVerdict{}, false
	}
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return promotePathVerdict{}, false
	}
	defer func() { _ = baseline.Close() }()
	roots := []projectroot.RootRef(nil)
	if svc != nil {
		roots = svc.taskRootRefs(ctx, task)
	}
	promote := PromoteRootsForTask(task, roots)
	verdict := assessPromotePath3Way(ctx, promote, task, rel, baseline)
	return verdict, true
}

func computePathPromoteOrder(
	ctx context.Context,
	svc *MergeService,
	pending promotionSiblings,
	task *api.WorkerTask,
	rel string,
	baseline *workspacebaseline.Reader,
	verdict promotePathVerdict,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	siblingIDs = idset.UnionSorted(nil, siblingIDs)
	if len(siblingIDs) == 0 {
		return out
	}
	if svc == nil {
		return tierAPathOrder(rel, siblingIDs)
	}

	promote := PromoteRootsForTask(task, svc.taskRootRefs(ctx, task))
	_, branchRaw, branchPresent, err := promote.ReadPairBytes(task, rel)
	if err != nil || !branchPresent {
		return tierAPathOrder(rel, siblingIDs)
	}
	branchText, ok := openPromoteText(branchRaw)
	if !ok {
		return tierAPathOrder(rel, siblingIDs)
	}
	branch := branchText.content

	if verdict.isConflict {
		return simulateCleanAfter(ctx, svc, pending, task, rel, baseline, branch, siblingIDs)
	}
	if verdict.noop {
		return out
	}

	var blockedBy []string
	inconclusive := false
	for _, sibID := range siblingIDs {
		sibTask := pending.byID[sibID]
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
		after := assessPromotePathWithContent(ctx, sibVerdict.merged, branch, rel, baseline, true, true)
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
	pending promotionSiblings,
	task *api.WorkerTask,
	rel string,
	baseline *workspacebaseline.Reader,
	branch string,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	promote := PromoteRootsForTask(task, svc.taskRootRefs(ctx, task))
	primaryRaw, _, branchPresent, err := promote.ReadPairBytes(task, rel)
	if err != nil || !branchPresent {
		return out
	}
	primaryText, ok := openPromoteText(primaryRaw)
	if !ok {
		return out
	}
	simulated := primaryText.content
	var promoteAfter []string
	for _, sibID := range siblingIDs {
		sibTask := pending.byID[sibID]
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
	after := assessPromotePathWithContent(ctx, simulated, branch, rel, baseline, true, true)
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
	assessment *PromoteAssessment, baseline *workspacebaseline.Reader,
) error {
	if len(assessment.CleanPaths) == 0 && len(assessment.Conflicts) == 0 {
		return nil
	}
	pending, err := svc.promotionSiblings(ctx, sessionID, task.ID)
	if err != nil {
		return err
	}
	if len(pending.byPath) == 0 {
		return nil
	}
	promote := PromoteRootsForTask(task, svc.taskRootRefs(ctx, task))
	addOrder := func(rel string, conflict *PromoteConflict) {
		siblings := pending.byPath[rel]
		if len(siblings) == 0 {
			return
		}
		assessment.OverlapJobIDs = idset.UnionSorted(assessment.OverlapJobIDs, siblings)
		if conflict != nil {
			conflict.OverlapJobIDs = siblings
		}
		// A checkpoint without a text baseline can establish overlap but cannot simulate order.
		if baseline == nil {
			assessment.PathOrders = append(assessment.PathOrders, tierAPathOrder(rel, siblings))
			return
		}
		var verdict promotePathVerdict
		if conflict != nil {
			verdict = promotePathVerdict{isConflict: true, conflict: *conflict}
		} else {
			verdict = assessPromotePath3Way(ctx, promote, task, rel, baseline)
		}
		order := computePathPromoteOrder(ctx, svc, pending, task, rel, baseline, verdict, siblings)
		assessment.PathOrders = append(assessment.PathOrders, order)
	}
	for _, rel := range assessment.CleanPaths {
		addOrder(rel, nil)
	}
	for i := range assessment.Conflicts {
		c := &assessment.Conflicts[i]
		addOrder(c.Path, c)
	}
	return nil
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
