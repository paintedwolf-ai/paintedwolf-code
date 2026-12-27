package sourceapi

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/workscope"
)

func (s *Watch) beginProjectWatchWork(parent context.Context, projectID string) (context.Context, func(), error) {
	watchCtx, finishWatch, err := s.watchWork.Begin(context.WithoutCancel(parent))
	if err != nil {
		return nil, nil, err
	}
	s.watchBindingMu.Lock()
	if s.suspendedWatches[projectID] > 0 {
		s.watchBindingMu.Unlock()
		finishWatch()
		return nil, nil, context.Canceled
	}
	if s.projectWatchWork == nil {
		s.projectWatchWork = make(map[string]*workscope.Group)
	}
	group := s.projectWatchWork[projectID]
	if group == nil {
		group = &workscope.Group{}
		s.projectWatchWork[projectID] = group
	}
	projCtx, finishProj, err := group.Begin(watchCtx)
	s.watchBindingMu.Unlock()
	if err != nil {
		finishWatch()
		return nil, nil, err
	}
	return projCtx, func() {
		finishProj()
		finishWatch()
	}, nil
}

func (s *Watch) stopProjectWatchWork(ctx context.Context, projectID string) error {
	s.watchBindingMu.Lock()
	group := s.projectWatchWork[projectID]
	delete(s.projectWatchWork, projectID)
	if group != nil {
		group.Stop()
	}
	s.watchBindingMu.Unlock()
	if group == nil {
		return nil
	}
	return group.Wait(ctx)
}

func (s *Watch) stopAllProjectWatchWork() {
	s.watchBindingMu.Lock()
	groups := make([]*workscope.Group, 0, len(s.projectWatchWork))
	for _, group := range s.projectWatchWork {
		if group != nil {
			groups = append(groups, group)
		}
	}
	s.projectWatchWork = nil
	s.watchBindingMu.Unlock()
	for _, group := range groups {
		group.Stop()
	}
}

func (s *Watch) bindWorkspaceWatch(ctx context.Context, p *project.Project) (bound bool, active bool, state *projectWatchCoverage, boundGen uint64) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if s.suspendedWatches[p.ID] > 0 {
		return false, false, nil, 0
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current.RootsGeneration != p.RootsGeneration {
		return false, false, nil, 0
	}
	roots := make([]sourcefeed.RootSpec, 0, len(p.Roots))
	for _, r := range p.Roots {
		roots = append(roots, sourcefeed.RootSpec{ID: r.ID, WorkspaceID: p.WorkspaceID(), Path: r.Path})
	}
	bound = sourcefeed.EnsureProjectWatch(ctx, &s.watches, p.ID, p.SourceBranch.String(), roots, func(ctx context.Context, _ string, batch sourcefeed.ExternalBatch) {
		s.observeWorkspaceChanges(ctx, p, batch)
	})
	state, boundGen = s.bindWatchCoverageState(p.ID, p.Roots)
	return bound, true, state, boundGen
}

func (s *Watch) watchBindingCurrent(ctx context.Context, p *project.Project) bool {
	if s == nil || p == nil || s.ProjectRegistry == nil || ctx.Err() != nil {
		return false
	}
	s.watchBindingMu.Lock()
	suspended := s.suspendedWatches[p.ID] > 0
	s.watchBindingMu.Unlock()
	if suspended {
		return false
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration || ctx.Err() != nil {
		return false
	}
	s.watchBindingMu.Lock()
	suspended = s.suspendedWatches[p.ID] > 0
	s.watchBindingMu.Unlock()
	return !suspended
}

// RebindProjectWatch updates an active project watch to the project's current
// roots without interrupting surviving roots, or stops it when no roots remain.
func (s *Watch) RebindProjectWatch(ctx context.Context, p *project.Project) error {
	if p == nil {
		return nil
	}
	if len(p.Roots) == 0 {
		return s.StopProjectWatch(ctx, p.ID)
	}
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	s.retainProjectWatchCoverageRoots(p.ID, p.Roots)
	if s.suspendedWatches[p.ID] > 0 {
		return nil
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current.RootsGeneration != p.RootsGeneration {
		return nil
	}
	roots := make([]sourcefeed.RootSpec, 0, len(p.Roots))
	for _, r := range p.Roots {
		roots = append(roots, sourcefeed.RootSpec{ID: r.ID, WorkspaceID: p.WorkspaceID(), Path: r.Path})
	}
	sourcefeed.EnsureProjectWatch(ctx, &s.watches, p.ID, p.SourceBranch.String(), roots, func(ctx context.Context, _ string, batch sourcefeed.ExternalBatch) {
		s.observeWorkspaceChanges(ctx, p, batch)
	})
	return nil
}

// StopProjectWatch drains the project's watch work, stops its source watch,
// and clears its tracked coverage state.
func (s *Watch) StopProjectWatch(ctx context.Context, projectID string) error {
	s.clearProjectWatchCoverage(projectID)
	waitErr := s.stopProjectWatchWork(ctx, projectID)
	return errors.Join(waitErr, sourcefeed.StopProjectWatch(ctx, projectID))
}

// SuspendProjectWatch closes binding admission, drains project watch work, and
// stops the project's watch callbacks until resume.
func (s *Watch) SuspendProjectWatch(ctx context.Context, projectID string) (func(), error) {
	s.watchBindingMu.Lock()
	if s.suspendedWatches == nil {
		s.suspendedWatches = make(map[string]int)
	}
	s.suspendedWatches[projectID]++
	s.clearProjectWatchCoverage(projectID)
	group := s.projectWatchWork[projectID]
	delete(s.projectWatchWork, projectID)
	if group != nil {
		group.Stop()
	}
	s.watchBindingMu.Unlock()
	resume := sync.OnceFunc(func() {
		s.watchBindingMu.Lock()
		defer s.watchBindingMu.Unlock()
		if s.suspendedWatches[projectID] <= 1 {
			delete(s.suspendedWatches, projectID)
		} else {
			s.suspendedWatches[projectID]--
		}
	})
	var waitErr error
	if group != nil {
		waitErr = group.Wait(ctx)
	}
	return resume, errors.Join(waitErr, sourcefeed.StopProjectWatch(ctx, projectID))
}

// Uncovered roots cannot account for edits made before binding; roots whose
// physical watcher already held continuous complete coverage stay valid.
func uncoveredWorkspaceRoots(p *project.Project) []string {
	if p == nil {
		return nil
	}
	var out []string
	for _, root := range p.Roots {
		if !repochange.Coverage(root.Path).Complete {
			out = append(out, root.Path)
		}
	}
	return out
}

func resyncUncoveredRoots(ctx context.Context, paths []string) {
	for _, rootPath := range paths {
		repochange.NotifyCoverageResync(ctx, rootPath)
	}
}
