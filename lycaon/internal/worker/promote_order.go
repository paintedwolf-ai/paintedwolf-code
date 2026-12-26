package worker

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/projectroot"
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

func sequentialOrder(rel string) PromotePathOrder {
	return PromotePathOrder{
		Path: rel, Order: api.WorkerPromoteOrderSequential,
		PromoteOrderNote: fmt.Sprintf("shares `%s` with pending siblings — promote sequentially and re-preview after each landing", rel),
	}
}

// A pair can be independent only when both orders reach the same text.
func (s promotionSibling) pairOrder(ctx context.Context, identity promoteIdentity, rel string, baseline *workspacebaseline.Reader, current promotePathVerdict) PromotePathOrder {
	otherRel := projectroot.BaselineDisplayPath(s.promote.Roots, identity.RootID, identity.ScopeRel)
	otherBase, err := workspacebaseline.Open(ctx, s.task.WorkspaceBaselinePath, workspacebaseline.ContentStore(s.task.WorkspaceBaselinePath))
	if err != nil {
		return sequentialOrder(rel)
	}
	defer func() { _ = otherBase.Close() }()
	other := assessPromotePath3Way(ctx, s.promote, s.task, otherRel, otherBase)
	if other.isConflict || other.noop || other.isDelete || other.encoding != current.encoding || other.primary.exists != current.primary.exists || !bytes.Equal(other.primary.content, current.primary.content) {
		return sequentialOrder(rel)
	}
	after := assessPromoteText(ctx, mergeEntry{other.merged, true}, promoteText{current.branchText, current.encoding}, true, rel, baseline)
	out := PromotePathOrder{Path: rel}
	if current.isConflict {
		if after.isConflict {
			return sequentialOrder(rel)
		}
		out.Order = api.WorkerPromoteOrderCleanAfter
		out.PromoteAfter = []string{s.task.ID}
		out.PromoteOrderNote = "conflict vs current primary; clean once the results in promote_after land"
		return out
	}
	if after.isConflict {
		if after.conflict.Reason != api.WorkerPromoteReasonThreeWayUnresolved {
			return sequentialOrder(rel)
		}
		out.Order = api.WorkerPromoteOrderCleanIfFirst
		out.BlockedBy = []string{s.task.ID}
		out.PromoteOrderNote = "clean vs current primary; promote before the results in blocked_by or re-preview after they land"
		return out
	}
	reverse := assessPromoteText(ctx, mergeEntry{current.merged, true}, promoteText{other.branchText, other.encoding}, true, otherRel, otherBase)
	if reverse.isConflict || reverse.merged != after.merged {
		return sequentialOrder(rel)
	}
	out.Order = api.WorkerPromoteOrderIndependent
	out.PromoteOrderNote = "clean vs current primary; sibling order does not change outcome"
	return out
}

func enrichAssessmentPromoteOrders(
	ctx context.Context,
	svc *MergeService,
	sessionID string,
	task *api.WorkerTask,
	promote PromoteRoots,
	assessment *PromoteAssessment,
	baseline *workspacebaseline.Reader,
	verdicts map[string]promotePathVerdict,
) error {
	if len(assessment.CleanPaths) == 0 && len(assessment.Conflicts) == 0 {
		return nil
	}
	pending, err := svc.promotionSiblings(ctx, sessionID, task.ID)
	if err != nil {
		return err
	}
	assessment.UnknownOverlap = pending.unknown
	if len(pending.exact) == 0 {
		return nil
	}

	addOrder := func(rel string, conflict *PromoteConflict) error {
		identity, err := promote.locateIdentity(task, rel)
		if err != nil {
			return err
		}
		siblings, nested := pending.overlap(identity)
		if len(siblings) == 0 {
			return nil
		}
		assessment.OverlapJobIDs = idset.UnionSorted(assessment.OverlapJobIDs, siblings)
		if conflict != nil {
			conflict.OverlapJobIDs = siblings
		}
		if pending.unknown != nil {
			return nil
		}
		order := sequentialOrder(rel)
		// A listed change matching the project today can start writing again
		// after another result lands. Only a single pair admits simulation.
		current := verdicts[rel]
		if !nested && len(siblings) == 1 && !pending.byID[siblings[0]].sealed && current.encoding != "" && !current.noop && (conflict == nil || conflict.Reason == api.WorkerPromoteReasonThreeWayUnresolved) {
			order = pending.byID[siblings[0]].pairOrder(ctx, identity, rel, baseline, current)
		}
		assessment.PathOrders = append(assessment.PathOrders, order)
		return nil
	}
	for _, rel := range assessment.CleanPaths {
		if err := addOrder(rel, nil); err != nil {
			return err
		}
	}
	for i := range assessment.Conflicts {
		c := &assessment.Conflicts[i]
		if err := addOrder(c.Path, c); err != nil {
			return err
		}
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

func aggregateOverlayPromoteOrder(orders []PromotePathOrder) (api.WorkerPromoteOrderKind, []string, []string) {
	var after, before []string
	var kind api.WorkerPromoteOrderKind
	for _, row := range orders {
		if row.Order == api.WorkerPromoteOrderSequential {
			return row.Order, nil, nil
		}
		if kind == "" || row.Order != api.WorkerPromoteOrderIndependent {
			kind = row.Order
		}
		after = idset.UnionSorted(after, row.PromoteAfter)
		before = idset.UnionSorted(before, row.BlockedBy)
	}
	for _, id := range before {
		if slices.Contains(after, id) {
			return api.WorkerPromoteOrderSequential, nil, nil
		}
	}
	if len(before) > 0 {
		kind = api.WorkerPromoteOrderCleanIfFirst
	}
	return kind, after, before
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
