package sourceapi

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/workscope"
)

type projectWatchControl struct {
	stopSeq   uint64
	stopping  int
	wantStart bool
	group     *workscope.Group
	draining  map[*workscope.Group]struct{}
}

func (s *Watch) projectWatchControlLocked(projectID string) *projectWatchControl {
	if s.projectWatches == nil {
		s.projectWatches = make(map[string]*projectWatchControl)
	}
	ctrl := s.projectWatches[projectID]
	if ctrl == nil {
		ctrl = &projectWatchControl{draining: make(map[*workscope.Group]struct{})}
		s.projectWatches[projectID] = ctrl
	}
	return ctrl
}

func (s *Watch) requestProjectWatchStart(projectID string) (stopSeq uint64, deferred bool) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	ctrl := s.projectWatchControlLocked(projectID)
	if s.suspendedWatches[projectID] > 0 {
		return ctrl.stopSeq, true
	}
	if ctrl.stopping > 0 || len(ctrl.draining) > 0 {
		ctrl.wantStart = true
		return ctrl.stopSeq, true
	}
	return ctrl.stopSeq, false
}

func (s *Watch) beginProjectWatchWork(parent context.Context, projectID string, stopSeq uint64, checkSeq bool) (context.Context, func(), error) {
	watchCtx, finishWatch, err := s.watchWork.Begin(parent)
	if err != nil {
		return nil, nil, err
	}
	s.watchBindingMu.Lock()
	ctrl := s.projectWatchControlLocked(projectID)
	if s.suspendedWatches[projectID] > 0 || ctrl.stopping > 0 || len(ctrl.draining) > 0 || (checkSeq && ctrl.stopSeq != stopSeq) {
		s.watchBindingMu.Unlock()
		finishWatch()
		return nil, nil, context.Canceled
	}
	if ctrl.group == nil {
		ctrl.group = &workscope.Group{}
	}
	projCtx, finishProj, err := ctrl.group.Begin(watchCtx)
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
	var groups []*workscope.Group
	for _, ctrl := range s.projectWatches {
		ctrl.stopSeq++
		ctrl.wantStart = false
		if ctrl.group != nil {
			groups = append(groups, ctrl.group)
			ctrl.group = nil
		}
		for g := range ctrl.draining {
			groups = append(groups, g)
		}
	}
	s.watchBindingMu.Unlock()
	for _, g := range groups {
		g.Stop()
	}
}

func (s *Watch) bindWorkspaceWatchForSeq(ctx context.Context, p *project.Project, stopSeq uint64, checkSeq bool) (bound bool, active bool, state *projectWatchCoverage, boundGen uint64) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	ctrl := s.projectWatchControlLocked(p.ID)
	if s.suspendedWatches[p.ID] > 0 || ctrl.stopping > 0 || len(ctrl.draining) > 0 || (checkSeq && ctrl.stopSeq != stopSeq) {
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
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if s.suspendedWatches[p.ID] > 0 {
		return false
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	return err == nil && current != nil && current.RootsGeneration == p.RootsGeneration
}

// RebindProjectWatch updates an active project watch to the project's current
// roots without interrupting surviving roots, or stops it when no roots remain.
func (s *Watch) RebindProjectWatch(ctx context.Context, p *project.Project) error {
	if p == nil {
		return nil
	}
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if len(p.Roots) == 0 {
		s.clearProjectWatchCoverage(p.ID)
		return sourcefeed.StopProjectWatch(ctx, p.ID)
	}
	s.retainProjectWatchCoverageRoots(p.ID, p.Roots)
	ctrl := s.projectWatchControlLocked(p.ID)
	if s.suspendedWatches[p.ID] > 0 || ctrl.stopping > 0 || len(ctrl.draining) > 0 {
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

// StopProjectWatch stops the project's source watch and clears its tracked coverage state.
func (s *Watch) StopProjectWatch(ctx context.Context, projectID string) error {
	return s.stopProjectWatch(ctx, projectID, false)
}

// SuspendProjectWatch closes binding admission and drains callbacks until resume.
func (s *Watch) SuspendProjectWatch(ctx context.Context, projectID string) (func(), error) {
	err := s.stopProjectWatch(ctx, projectID, true)
	resume := sync.OnceFunc(func() {
		s.watchBindingMu.Lock()
		if s.suspendedWatches[projectID] <= 1 {
			delete(s.suspendedWatches, projectID)
		} else {
			s.suspendedWatches[projectID]--
		}
		s.watchBindingMu.Unlock()
	})
	return resume, err
}

func (s *Watch) stopProjectWatch(ctx context.Context, projectID string, suspend bool) error {
	s.watchBindingMu.Lock()
	ctrl := s.projectWatchControlLocked(projectID)
	ctrl.stopSeq++
	ctrl.wantStart = false
	ctrl.stopping++
	if suspend {
		if s.suspendedWatches == nil {
			s.suspendedWatches = make(map[string]int)
		}
		s.suspendedWatches[projectID]++
	}
	var toDrain []*workscope.Group
	if ctrl.group != nil {
		g := ctrl.group
		ctrl.group = nil
		ctrl.draining[g] = struct{}{}
	}
	for g := range ctrl.draining {
		toDrain = append(toDrain, g)
	}
	s.clearProjectWatchCoverage(projectID)
	s.watchBindingMu.Unlock()

	for _, g := range toDrain {
		g.Stop()
	}

	var drainErr error
	var unfinished []*workscope.Group
	for i, g := range toDrain {
		if err := g.Wait(ctx); err != nil {
			drainErr = err
			unfinished = toDrain[i:]
			break
		}
	}
	if len(unfinished) > 0 {
		s.background.Go(context.WithoutCancel(ctx), func(bgCtx context.Context) {
			for _, g := range unfinished {
				_ = g.Wait(bgCtx)
			}
			_ = sourcefeed.StopProjectWatch(bgCtx, projectID)
			s.finishProjectWatchStop(bgCtx, projectID, toDrain)
		})
		return drainErr
	}
	stopErr := sourcefeed.StopProjectWatch(ctx, projectID)
	s.finishProjectWatchStop(context.WithoutCancel(ctx), projectID, toDrain)
	return stopErr
}

func (s *Watch) finishProjectWatchStop(ctx context.Context, projectID string, drained []*workscope.Group) {
	s.watchBindingMu.Lock()
	ctrl := s.projectWatchControlLocked(projectID)
	for _, g := range drained {
		delete(ctrl.draining, g)
	}
	if ctrl.stopping > 0 {
		ctrl.stopping--
	}
	restart := ctrl.wantStart && ctrl.stopping == 0 && len(ctrl.draining) == 0 && s.suspendedWatches[projectID] == 0
	if restart {
		ctrl.wantStart = false
	}
	s.watchBindingMu.Unlock()
	if restart {
		s.ScheduleSourceWatch(ctx, projectID)
	}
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
