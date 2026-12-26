package worker

import (
	"context"
	"fmt"
	"sort"
	"strings"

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

func (s promotionSibling) verdict(ctx context.Context, identity promoteIdentity) (promotePathVerdict, bool) {
	if s.reclaimed {
		return promotePathVerdict{}, false
	}
	task := s.task
	rel := projectroot.BaselineDisplayPath(s.promote.Roots, identity.RootID, identity.ScopeRel)
	baseline, err := workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
	if err != nil {
		return promotePathVerdict{}, false
	}
	defer func() { _ = baseline.Close() }()
	return assessPromotePath3Way(ctx, s.promote, task, rel, baseline), true
}

func (promote PromoteRoots) computePathPromoteOrder(
	ctx context.Context,
	identity promoteIdentity,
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

	primaryRaw, branchRaw, branchPresent, err := promote.ReadPairBytes(task, rel)
	if err != nil || !branchPresent {
		return tierAPathOrder(rel, siblingIDs)
	}
	branchText, ok := openPromoteText(branchRaw)
	if !ok {
		return tierAPathOrder(rel, siblingIDs)
	}
	branch := branchText.content

	if verdict.isConflict {
		return simulateCleanAfter(ctx, identity, pending, primaryRaw, rel, baseline, branch, siblingIDs)
	}
	if verdict.noop {
		return out
	}

	var blockedBy []string
	inconclusive := false
	for _, sibID := range siblingIDs {
		sibVerdict, ok := pending.byID[sibID].verdict(ctx, identity)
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
		after := assessPromotePathWithContent(ctx, sibVerdict.merged, branch, rel, baseline, true)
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
	identity promoteIdentity,
	pending promotionSiblings,
	primaryRaw []byte,
	rel string,
	baseline *workspacebaseline.Reader,
	branch string,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}

	primaryText, ok := openPromoteText(primaryRaw)
	if !ok {
		return tierAPathOrder(rel, siblingIDs)
	}
	simulated := primaryText.content
	var promoteAfter []string
	for _, sibID := range siblingIDs {
		sibVerdict, ok := pending.byID[sibID].verdict(ctx, identity)
		if !ok {
			return tierAPathOrder(rel, siblingIDs)
		}
		if sibVerdict.noop || sibVerdict.isConflict {
			continue
		}
		simulated = sibVerdict.merged
		promoteAfter = append(promoteAfter, sibID)
	}
	if len(promoteAfter) == 0 {
		return out
	}
	after := assessPromotePathWithContent(ctx, simulated, branch, rel, baseline, true)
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
	promote PromoteRoots,
	assessment *PromoteAssessment,
	baseline *workspacebaseline.Reader,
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

	var opened *workspacebaseline.Reader
	defer func() {
		if opened != nil {
			_ = opened.Close()
		}
	}()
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
		// Only two edits to the same file can be simulated as a text merge.
		if !nested && baseline == nil && task.WorkspaceBaselinePath != "" {
			opened, err = workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
			if err != nil {
				return err
			}
			baseline = opened
		}
		if baseline == nil || nested {
			assessment.PathOrders = append(assessment.PathOrders, tierAPathOrder(rel, siblings))
			return nil
		}
		var verdict promotePathVerdict
		if conflict != nil {
			verdict = promotePathVerdict{isConflict: true, conflict: *conflict}
		} else {
			verdict = assessPromotePath3Way(ctx, promote, task, rel, baseline)
		}
		order := promote.computePathPromoteOrder(ctx, identity, pending, task, rel, baseline, verdict, siblings)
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
