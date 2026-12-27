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

type pendingSiblings struct {
	byPath     map[string][]string
	byID       map[string]*api.WorkerTask
	unread     []string
	listUnread bool
}

// Missing paths limit advice, never the comparison of the selected result.
func (s *MergeService) siblingChanges(ctx context.Context, sessionID, jobID string) *pendingSiblings {
	pending := &pendingSiblings{byPath: make(map[string][]string), byID: make(map[string]*api.WorkerTask)}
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
		if task.ID == jobID {
			continue
		}
		roots := s.taskRootRefs(ctx, task)
		paths, err := session.InspectOverlayChanges(ctx, task, roots, "")
		if err == nil && task.WorkspaceBaselinePath != "" && task.WorkspaceOverlayPath == "" {
			var files []string
			files, err = expandOverlayPromoteFiles(PromoteRootsForTask(task, roots), paths)
			paths = unionPromotePaths(paths, files)
		}
		if err != nil {
			pending.unread = append(pending.unread, task.ID)
		}
		pending.byID[task.ID] = task
		for _, path := range paths {
			pending.byPath[path] = append(pending.byPath[path], task.ID)
		}
	}
	return pending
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
	siblings *pendingSiblings,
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
	for _, id := range siblingIDs {
		other := siblings.byID[id]
		if other == nil || other.WorkspaceBaselinePath == "" {
			return tierAPathOrder(rel, siblingIDs)
		}
	}

	promote := PromoteRootsForTask(task, svc.taskRootRefs(ctx, task))
	_, branchRaw, branchPresent, err := promote.ReadPairBytes(ctx, task, rel)
	if err != nil || !branchPresent {
		return tierAPathOrder(rel, siblingIDs)
	}
	branchText, ok := openPromoteText(branchRaw)
	if !ok {
		return tierAPathOrder(rel, siblingIDs)
	}
	branch := branchText.content

	verdicts := make(map[string]promotePathVerdict, len(siblingIDs))
	for _, id := range siblingIDs {
		v, ok := siblingVerdictForPath(ctx, svc, siblings.byID[id], rel)
		if !ok || v.unread {
			siblings.unread = append(siblings.unread, id)
			continue
		}
		verdicts[id] = v
	}
	if len(verdicts) != len(siblingIDs) {
		return PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderSequential}
	}
	if verdict.isConflict {
		return simulateCleanAfter(ctx, svc, verdicts, task, rel, baseline, branch, siblingIDs)
	}
	if verdict.noop {
		return out
	}
	var blockedBy []string
	inconclusive := false
	for _, sibID := range siblingIDs {
		sibVerdict := verdicts[sibID]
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
	if inconclusive {
		return tierAPathOrder(rel, siblingIDs)
	}
	if len(blockedBy) > 0 {
		out.Order = api.WorkerPromoteOrderCleanIfFirst
		out.BlockedBy = blockedBy
		out.PromoteOrderNote = "clean vs current primary; promote before the results in blocked_by or re-preview after they land"
		return out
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
	verdicts map[string]promotePathVerdict,
	task *api.WorkerTask,
	rel string,
	baseline *workspacebaseline.Reader,
	branch string,
	siblingIDs []string,
) PromotePathOrder {
	out := PromotePathOrder{Path: rel, Order: api.WorkerPromoteOrderIndependent}
	promote := PromoteRootsForTask(task, svc.taskRootRefs(ctx, task))
	primaryRaw, _, branchPresent, err := promote.ReadPairBytes(ctx, task, rel)
	if err != nil || !branchPresent {
		return tierAPathOrder(rel, siblingIDs)
	}
	primaryText, ok := openPromoteText(primaryRaw)
	if !ok {
		return tierAPathOrder(rel, siblingIDs)
	}
	simulated := primaryText.content
	var promoteAfter []string
	for _, sibID := range siblingIDs {
		sibVerdict := verdicts[sibID]
		if sibVerdict.noop || sibVerdict.isConflict {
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
	assessment *PromoteAssessment,
) error {
	siblings := svc.siblingChanges(ctx, sessionID, task.ID)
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
	promote := PromoteRootsForTask(task, svc.taskRootRefs(ctx, task))
	add := func(rel string, conflict *PromoteConflict) {
		ids := idset.UnionSorted(nil, siblings.byPath[rel])
		if len(ids) == 0 {
			return
		}
		assessment.OverlapJobIDs = idset.UnionSorted(assessment.OverlapJobIDs, ids)
		if conflict != nil {
			conflict.OverlapJobIDs = ids
		}
		// Three-way ordering requires the original baseline as well as both results.
		order := tierAPathOrder(rel, ids)
		if baseline != nil {
			var verdict promotePathVerdict
			if conflict != nil {
				verdict = promotePathVerdict{isConflict: true, conflict: *conflict}
			} else {
				verdict = assessPromotePath3Way(ctx, promote, task, rel, baseline)
			}
			order = computePathPromoteOrder(ctx, svc, siblings, task, rel, baseline, verdict, ids)
		}
		assessment.PathOrders = append(assessment.PathOrders, order)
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
