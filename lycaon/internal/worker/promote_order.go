package worker

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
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

// landSibling returns what a path would hold once a pending result had landed
// on project, and whether that result changes it. It reports false when the
// result cannot be read or does not merge.
func (s *MergeService) landSibling(ctx context.Context, sessionID, jobID, rel string, project []byte) (content []byte, changed, ok bool) {
	task := s.pendingOverlayByID(ctx, sessionID, jobID)
	if task == nil || !session.OverlayWorkspaceAvailable(task) {
		return nil, false, false
	}
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return nil, false, false
	}
	defer func() { _ = baseline.Close() }()
	result, err := newPathResult(PromoteRootsForTask(task, s.taskRootRefs(ctx, task)), task, rel, baseline)
	if err != nil {
		return nil, false, false
	}
	verdict := result.onto(ctx, project)
	if verdict.isConflict {
		return nil, false, false
	}
	if verdict.noop || bytes.Equal(verdict.content, project) {
		return project, false, true
	}
	return verdict.content, true, true
}

func computePathPromoteOrder(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	rel string,
	baseline *workspacebaseline.Reader,
	conflicts bool,
	siblingIDs []string,
) PromotePathOrder {
	result, err := newPathResult(PromoteRootsForTask(task, svc.taskRootRefs(ctx, task)), task, rel, baseline)
	if err != nil {
		return undecidedPathOrder(rel)
	}
	project, _, _, err := readOptionalPromoteFile(result.identity.Primary)
	if err != nil {
		return undecidedPathOrder(rel)
	}
	siblingIDs = idset.UnionSorted(nil, siblingIDs)
	current := result.onto(ctx, project)
	switch {
	case current.unread:
		return undecidedPathOrder(rel)
	case conflicts || current.isConflict:
		return orderConflictingPath(ctx, svc, sessionID, result, rel, project, siblingIDs)
	case current.noop:
		return PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	}

	var blockedBy []string
	undecided := false
	for _, sibID := range siblingIDs {
		landed, changed, ok := svc.landSibling(ctx, sessionID, sibID, rel, project)
		undecided = undecided || !ok
		if changed && result.onto(ctx, landed).isConflict {
			blockedBy = append(blockedBy, sibID)
		}
	}
	if len(blockedBy) > 0 {
		return PromotePathOrder{
			Path: rel, Order: api.WorkerPromoteOrderCleanIfFirst, BlockedBy: blockedBy,
			PromoteOrderNote: "clean vs current primary; promote before the results in blocked_by or re-preview after they land",
		}
	}
	if undecided {
		return undecidedPathOrder(rel)
	}
	return PromotePathOrder{
		Path: rel, Order: api.WorkerPromoteOrderIndependent,
		PromoteOrderNote: "clean vs current primary; sibling order does not change outcome",
	}
}

// undecidedPathOrder names no result to land first, because none is known to help.
func undecidedPathOrder(rel string) PromotePathOrder {
	return PromotePathOrder{
		Path:  rel,
		Order: api.WorkerPromoteOrderSequential,
		PromoteOrderNote: fmt.Sprintf("shares `%s` with pending siblings, and what their landing would change could not be worked out — "+
			"promote sequentially and re-preview after each landing", rel),
	}
}

// orderConflictingPath lands the siblings on project one after the other until
// the conflicting result merges. A sibling that does not merge is left out.
func orderConflictingPath(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	result pathResult,
	rel string,
	project []byte,
	siblingIDs []string,
) PromotePathOrder {
	var landed []string
	undecided := false
	for _, sibID := range siblingIDs {
		next, changed, ok := svc.landSibling(ctx, sessionID, sibID, rel, project)
		undecided = undecided || !ok
		if !changed {
			continue
		}
		project, landed = next, append(landed, sibID)
		if !result.onto(ctx, project).isConflict {
			return PromotePathOrder{
				Path: rel, Order: api.WorkerPromoteOrderCleanAfter, PromoteAfter: landed,
				PromoteOrderNote: "conflict vs current primary; clean once the results in promote_after land",
			}
		}
	}
	// Of several siblings, only this one order was tried.
	if undecided || len(landed) > 0 && len(siblingIDs) > 1 {
		return undecidedPathOrder(rel)
	}
	return PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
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
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return
	}
	defer func() { _ = baseline.Close() }()
	assessment.PathOrders = nil

	addOrder := func(rel string, conflicts bool, siblings []string) {
		if len(siblings) == 0 {
			siblings = svc.overlapJobsForPath(ctx, sessionID, rel, task.ID)
		}
		if len(siblings) > 0 {
			assessment.PathOrders = append(assessment.PathOrders, computePathPromoteOrder(ctx, svc, sessionID, task, rel, baseline, conflicts, siblings))
		}
	}
	for _, rel := range assessment.CleanPaths {
		addOrder(rel, false, nil)
	}
	for _, c := range assessment.Conflicts {
		addOrder(c.Path, true, c.OverlapJobIDs)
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
