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

type drainingProjectWork struct {
	projectID string
	group     *workscope.Group
	cleanup   sync.Once
}

func (s *Watch) hasDrainingProjectWorkLocked(projectID string) bool {
	for draining := range s.drainingWatchWork {
		if draining.projectID == projectID {
			return true
		}
	}
	return false
}

func (s *Watch) forgetDrainingProjectWork(ctx context.Context, draining *drainingProjectWork) {
	_ = draining.group.Wait(ctx)
	s.watchBindingMu.Lock()
	delete(s.drainingWatchWork, draining)
	s.watchBindingMu.Unlock()
}

func (s *Watch) beginProjectWatchWork(parent context.Context, projectID string) (context.Context, func(), error) {
	watchCtx, finishWatch, err := s.watchWork.Begin(context.WithoutCancel(parent))
	if err != nil {
		return nil, nil, err
	}
	s.watchBindingMu.Lock()
	if s.suspendedWatches[projectID] > 0 || s.hasDrainingProjectWorkLocked(projectID) {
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

func (s *Watch) stopAllProjectWatchWork() {
	s.watchBindingMu.Lock()
	groups := make([]*workscope.Group, 0, len(s.projectWatchWork)+len(s.drainingWatchWork))
	for _, group := range s.projectWatchWork {
		if group != nil {
			groups = append(groups, group)
		}
	}
	for draining := range s.drainingWatchWork {
		if draining.group != nil {
			groups = append(groups, draining.group)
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
	if s.suspendedWatches[p.ID] > 0 || s.hasDrainingProjectWorkLocked(p.ID) {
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
	blocked := s.suspendedWatches[p.ID] > 0 || s.hasDrainingProjectWorkLocked(p.ID)
	s.watchBindingMu.Unlock()
	if blocked {
		return false
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration || ctx.Err() != nil {
		return false
	}
	s.watchBindingMu.Lock()
	blocked = s.suspendedWatches[p.ID] > 0 || s.hasDrainingProjectWorkLocked(p.ID)
	s.watchBindingMu.Unlock()
	return !blocked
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
	if s.suspendedWatches[p.ID] > 0 || s.hasDrainingProjectWorkLocked(p.ID) {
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

// StopProjectWatch seals project watch work, drains project work and feed
// callbacks, and then allows new starts again.
func (s *Watch) StopProjectWatch(ctx context.Context, projectID string) error {
	resume, err := s.SuspendProjectWatch(ctx, projectID)
	resume()
	return err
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
	if active := s.projectWatchWork[projectID]; active != nil {
		delete(s.projectWatchWork, projectID)
		active.Stop()
		if s.drainingWatchWork == nil {
			s.drainingWatchWork = make(map[*drainingProjectWork]struct{})
		}
		s.drainingWatchWork[&drainingProjectWork{projectID: projectID, group: active}] = struct{}{}
	}
	var draining []*drainingProjectWork
	for item := range s.drainingWatchWork {
		if item.projectID == projectID {
			draining = append(draining, item)
		}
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
	for _, item := range draining {
		if err := item.group.Wait(ctx); err != nil {
			waitErr = errors.Join(waitErr, err)
			detached := context.WithoutCancel(ctx)
			item.cleanup.Do(func() { go s.forgetDrainingProjectWork(detached, item) })
			continue
		}
		s.watchBindingMu.Lock()
		delete(s.drainingWatchWork, item)
		s.watchBindingMu.Unlock()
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
