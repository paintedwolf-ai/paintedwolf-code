package worker

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type promotionSiblings struct {
	unknown     *api.WorkerUnknownOverlap
	exact       map[layeredfs.QualifiedPath][]string
	descendants map[layeredfs.QualifiedPath][]string
}

func loadPromotionSiblings(s *MergeService, ctx context.Context, projectID, sessionID, skip string, excluded map[string]bool) (promotionSiblings, error) {
	if s == nil || s.Sessions == nil {
		return promotionSiblings{}, nil
	}
	results, err := s.Sessions.OpenResults(ctx, projectID, sessionID, skip)
	if err != nil {
		if ctx.Err() != nil {
			return promotionSiblings{}, ctx.Err()
		}
		return promotionSiblings{unknown: &api.WorkerUnknownOverlap{ListUnread: true}}, nil
	}
	out := promotionSiblings{exact: make(map[layeredfs.QualifiedPath][]string), descendants: make(map[layeredfs.QualifiedPath][]string)}
	for _, result := range results {
		var paths []layeredfs.QualifiedPath
		var readErr error
		for i := range result.Jobs {
			if excluded[result.Jobs[i].ID] {
				continue
			}
			readErr = readSiblingChanges(s, ctx, &result.Jobs[i], func(q layeredfs.QualifiedPath) { paths = append(paths, q) })
			if readErr != nil {
				break
			}
		}
		if readErr != nil || result.Handle == "" {
			if ctx.Err() != nil {
				return promotionSiblings{}, ctx.Err()
			}
			if out.unknown == nil {
				out.unknown = &api.WorkerUnknownOverlap{}
			}
			if result.Worker == "" {
				out.unknown.UnnamedCount++
			} else {
				out.unknown.Workers = append(out.unknown.Workers, result.Worker)
			}
			continue
		}
		for _, q := range paths {
			out.exact[q] = append(out.exact[q], result.Handle)
			for q.Rel = slashParent(q.Rel); q.Rel != ""; q.Rel = slashParent(q.Rel) {
				out.descendants[q] = append(out.descendants[q], result.Handle)
			}
		}
	}
	if out.unknown != nil {
		slices.Sort(out.unknown.Workers)
		out.unknown.Workers = slices.Compact(out.unknown.Workers)
	}
	return out, nil
}

func readSiblingChanges(s *MergeService, ctx context.Context, task *api.WorkerTask, add func(layeredfs.QualifiedPath)) error {
	if task.WorkspaceKind == api.WorkerWorkspaceKindUnreadable {
		return jobstate.ErrUnreadableAssignment
	}
	result, err := OpenPromoteResult(ctx, task, s.taskRootRefs(ctx, task))
	if err != nil {
		return err
	}
	changes, err := result.Changes(ctx)
	if err != nil {
		return err
	}
	for _, entry := range changes.Entries {
		identity, err := result.locateIdentity(task, entry.Path)
		if err != nil {
			return err
		}
		add(layeredfs.QualifiedPath{RootID: identity.RootID, Rel: identity.ScopeRel})
	}
	return nil
}

// A directory removal or replacement also overlaps a file below it.
// Inventory includes deletions, which no walk of the remaining tree can see.
func (s promotionSiblings) overlap(identity promoteIdentity) []string {
	q := layeredfs.QualifiedPath{RootID: identity.RootID, Rel: identity.ScopeRel}
	ids := idset.UnionSorted(s.exact[q], s.descendants[q])
	for q.Rel = slashParent(q.Rel); q.Rel != ""; q.Rel = slashParent(q.Rel) {
		if parents := s.exact[q]; len(parents) > 0 {
			ids = idset.UnionSorted(ids, parents)
		}
	}
	return ids
}

func (a PromoteAssessment) overlapHandles() []string {
	var handles []string
	for _, ids := range a.overlaps {
		handles = append(handles, ids...)
	}
	return idset.UnionSorted(handles)
}

func assessOverlaps(s *MergeService, ctx context.Context, sessionID string, task *api.WorkerTask, promote PromoteRoots, a *PromoteAssessment, excluded map[string]bool) error {
	if len(a.CleanPaths) == 0 && len(a.Conflicts) == 0 {
		return nil
	}
	pending, err := loadPromotionSiblings(s, ctx, task.ProjectID, sessionID, task.ID, excluded)
	if err != nil {
		return err
	}
	a.UnknownOverlap = pending.unknown
	if len(pending.exact) == 0 {
		return nil
	}
	a.overlaps = make(map[string][]string)
	inspect := func(path string) error {
		identity, err := promote.locateIdentity(task, path)
		if err != nil {
			return err
		}
		shared := pending.overlap(identity)
		if len(shared) > 0 {
			a.overlaps[path] = shared
		}
		return nil
	}
	for _, p := range a.CleanPaths {
		if err := inspect(p); err != nil {
			return err
		}
	}
	for i := range a.Conflicts {
		c := &a.Conflicts[i]
		if err := inspect(c.Path); err != nil {
			return err
		}
		c.OverlapOverlayIDs = a.overlaps[c.Path]
	}
	return nil
}
