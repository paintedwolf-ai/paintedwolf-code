package worker

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// PromotePathOrder is per-path merge ordering relative to pending sibling overlays.
type PromotePathOrder struct {
	overlaps         []string
	Path             string
	Order            api.WorkerPromoteOrderKind
	PromoteAfter     []string
	BlockedBy        []string
	PromoteOrderNote string
}

type pendingSiblings struct {
	byPath     map[string][]string
	byID       map[string]*PromoteResult
	unread     []string
	listUnread bool
}

// Missing paths limit advice, never the comparison of the selected result.
func (s *MergeService) siblingChanges(ctx context.Context, sessionID, jobID string, excluded map[string]bool) *pendingSiblings {
	pending := &pendingSiblings{byPath: make(map[string][]string), byID: make(map[string]*PromoteResult)}
	if s == nil || s.Sessions == nil {
		return pending
	}
	tasks, err := s.Sessions.ListPendingOverlayPromote(ctx, sessionID)
	if err != nil {
		pending.listUnread = true
		return pending
	}
	for i := range tasks {
		task := &tasks[i]
		if task.ID == jobID || excluded[task.ID] {
			continue
		}
		roots := s.taskRootRefs(ctx, task)
		promote, err := OpenPromoteResult(ctx, task, roots)
		if err != nil {
			pending.unread = append(pending.unread, task.ID)
			continue
		}
		changes, err := promote.Changes(ctx)
		paths := changes.Paths()
		if err == nil && task.WorkspaceBaselinePath != "" && promote.Live() {
			var files []string
			files, err = expandOverlayPromoteFiles(promote.PromoteRoots, paths)
			paths = unionPromotePaths(paths, files)
		}
		if err != nil {
			pending.unread = append(pending.unread, task.ID)
		}
		pending.byID[task.ID] = promote
		for _, path := range paths {
			pending.byPath[path] = append(pending.byPath[path], task.ID)
		}
	}
	return pending
}

func siblingVerdictForPath(ctx context.Context, promote *PromoteResult, rel string) (promotePathVerdict, bool) {
	task := promote.task
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return promotePathVerdict{}, false
	}
	defer func() { _ = baseline.Close() }()
	verdict := assessPromotePath3Way(ctx, promote, rel, baseline)
	return verdict, !verdict.unread
}

func computePathPromoteOrder(
	ctx context.Context,
	siblings *pendingSiblings,
	promote *PromoteResult,
	rel string,
	baseline *workspacebaseline.Reader,
	verdict promotePathVerdict,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	if len(siblingIDs) != 1 || verdict.unread {
		return tierAPathOrder(rel)
	}
	id := siblingIDs[0]
	other := siblings.byID[id]
	if other == nil || other.task.WorkspaceBaselinePath == "" {
		return tierAPathOrder(rel)
	}
	sibling, ok := siblingVerdictForPath(ctx, other, rel)
	if !ok {
		siblings.unread = append(siblings.unread, id)
		return tierAPathOrder(rel)
	}
	if sibling.isConflict || sibling.isDelete {
		return tierAPathOrder(rel)
	}
	if sibling.noop {
		if verdict.isConflict {
			return tierAPathOrder(rel)
		}
		return out
	}
	if verdict.isConflict && verdict.conflict.Reason != api.WorkerPromoteReasonThreeWayUnresolved {
		return tierAPathOrder(rel)
	}
	primaryRaw, branchRaw, present, err := promote.ReadPairBytes(ctx, rel)
	if err != nil || !present {
		return tierAPathOrder(rel)
	}
	branch, ok := openPromoteText(branchRaw)
	if !ok {
		return tierAPathOrder(rel)
	}
	primary, ok := openPromoteText(primaryRaw)
	if !ok || primary.content == sibling.merged {
		return tierAPathOrder(rel)
	}
	after := assessPromotePathWithContent(ctx, sibling.merged, branch.content, rel, baseline)
	if after.unread {
		return tierAPathOrder(rel)
	}
	if verdict.isConflict {
		if after.isConflict || after.noop || after.merged == sibling.merged {
			return tierAPathOrder(rel)
		}
		out.Order = api.WorkerPromoteOrderCleanAfter
		out.PromoteAfter = siblingIDs
		out.PromoteOrderNote = "conflict vs current primary; clean once the results in promote_after land"
		return out
	}
	if after.isConflict {
		out.Order = api.WorkerPromoteOrderCleanIfFirst
		out.BlockedBy = siblingIDs
		out.PromoteOrderNote = "clean vs current primary; promote before the results in blocked_by or re-preview after they land"
		return out
	}
	out.PromoteOrderNote = "clean vs current primary; sibling order does not change outcome"
	return out
}

func tierAPathOrder(rel string) PromotePathOrder {
	return PromotePathOrder{
		Path:             rel,
		Order:            api.WorkerPromoteOrderSequential,
		PromoteOrderNote: fmt.Sprintf("shares `%s` with pending siblings — promote sequentially and re-preview after each landing", rel),
	}
}

func enrichAssessmentPromoteOrders(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	promote *PromoteResult,
	assessment *PromoteAssessment,
	excluded map[string]bool,
) error {
	task := promote.task
	siblings := svc.siblingChanges(ctx, sessionID, task.ID, excluded)
	assessment.listUnread = siblings.listUnread
	if len(siblings.byPath) == 0 {
		assessment.unreadSiblings = siblings.unread
		return ctx.Err()
	}
	var err error
	var baseline *workspacebaseline.Reader
	if task.WorkspaceBaselinePath != "" {
		baseline, err = workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
		if err != nil {
			return err
		}
		defer func() { _ = baseline.Close() }()
	}
	add := func(rel string, conflict *PromoteConflict) {
		ids := idset.UnionSorted(nil, siblings.byPath[rel])
		if len(ids) == 0 {
			return
		}
		if conflict != nil {
			conflict.OverlapJobIDs = ids
		}
		// Three-way ordering requires the original baseline as well as both results.
		order := tierAPathOrder(rel)
		if baseline != nil {
			var verdict promotePathVerdict
			if conflict != nil {
				verdict = promotePathVerdict{isConflict: true, conflict: *conflict}
			} else {
				verdict = assessPromotePath3Way(ctx, promote, rel, baseline)
			}
			order = computePathPromoteOrder(ctx, siblings, promote, rel, baseline, verdict, ids)
		}
		order.overlaps = ids
		assessment.addPathOrder(order)
	}
	for _, path := range assessment.CleanPaths {
		add(path, nil)
	}
	for i := range assessment.Conflicts {
		add(assessment.Conflicts[i].Path, &assessment.Conflicts[i])
	}
	assessment.unreadSiblings = idset.UnionSorted(nil, siblings.unread)
	return ctx.Err()
}

func (assessment *PromoteAssessment) addPathOrder(order PromotePathOrder) {
	assessment.OverlapJobIDs = idset.UnionSorted(assessment.OverlapJobIDs, order.overlaps)
	assessment.PathOrders = append(assessment.PathOrders, order)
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

type promoteScope int

const (
	wholeResult promoteScope = iota
	fileSelection
)

// Settle advice while dependencies still name jobs, before the plan and tool
// take their separate projections. A path can have stronger evidence than the
// result as a whole, but unread siblings limit both.
func settlePromoteOrder(out *api.WorkerMergeResult, scope promoteScope) {
	out.PromoteAfter, out.BlockedBy = nil, nil
	if out.SiblingsUnread != nil {
		if scope == wholeResult {
			out.PromoteOrder = api.WorkerPromoteOrderSequential
		}
		for i := range out.PathStatus {
			row := &out.PathStatus[i]
			if row.PromoteOrder != "" {
				row.PromoteOrder, row.PromoteOrderNote = api.WorkerPromoteOrderSequential, ""
			}
			row.PromoteAfter, row.BlockedBy = nil, nil
		}
		return
	}
	if scope == fileSelection || len(out.OverlapJobIDs) == 0 {
		return
	}
	out.PromoteOrder = api.WorkerPromoteOrderSequential
	if len(out.OverlapJobIDs) != 1 {
		return
	}
	var order api.WorkerPromoteOrderKind
	for _, row := range out.PathStatus {
		if row.Status == api.WorkerPromotePathOutcomeConflict && row.PromoteOrder != api.WorkerPromoteOrderCleanAfter {
			return
		}
		switch row.PromoteOrder {
		case "", api.WorkerPromoteOrderIndependent:
			continue
		case api.WorkerPromoteOrderCleanAfter, api.WorkerPromoteOrderCleanIfFirst:
			if order != "" && order != row.PromoteOrder {
				return
			}
			order = row.PromoteOrder
		default:
			return
		}
	}
	out.PromoteOrder = order
	switch order {
	case api.WorkerPromoteOrderIndependent, api.WorkerPromoteOrderSequential, "":
		return
	case api.WorkerPromoteOrderCleanAfter:
		out.PromoteAfter = out.OverlapJobIDs
	case api.WorkerPromoteOrderCleanIfFirst:
		out.BlockedBy = out.OverlapJobIDs
	}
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
