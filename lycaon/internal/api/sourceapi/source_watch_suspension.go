package sourceapi

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcefeed"
)

// ProjectWatchBinding installs and removes a project's physical source watch.
type ProjectWatchBinding interface {
	Ensure(ctx context.Context, lifetime *sourcefeed.WatchLifetime, projectID, scopeID string, roots []sourcefeed.RootSpec, external sourcefeed.ExternalObserver) bool
	Stop(ctx context.Context, projectID string) error
}

type sourcefeedBinding struct{}

func (sourcefeedBinding) Ensure(ctx context.Context, lifetime *sourcefeed.WatchLifetime, projectID, scopeID string, roots []sourcefeed.RootSpec, external sourcefeed.ExternalObserver) bool {
	return sourcefeed.EnsureProjectWatch(ctx, lifetime, projectID, scopeID, roots, external)
}

func (sourcefeedBinding) Stop(ctx context.Context, projectID string) error {
	return sourcefeed.StopProjectWatch(ctx, projectID)
}

func (s *Watch) projectWatches() ProjectWatchBinding {
	if s.BindProjectWatch != nil {
		return s.BindProjectWatch
	}
	return sourcefeedBinding{}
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
	bound = s.projectWatches().Ensure(ctx, &s.watches, p.ID, p.SourceBranch.String(), roots, func(ctx context.Context, _ string, batch sourcefeed.ExternalBatch) {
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
		return s.projectWatches().Stop(ctx, p.ID)
	}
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
	s.projectWatches().Ensure(ctx, &s.watches, p.ID, p.SourceBranch.String(), roots, func(ctx context.Context, _ string, batch sourcefeed.ExternalBatch) {
		s.observeWorkspaceChanges(ctx, p, batch)
	})
	return nil
}

// StopProjectWatch stops the project's source watch and clears its tracked coverage state.
func (s *Watch) StopProjectWatch(ctx context.Context, projectID string) error {
	s.clearProjectWatchCoverage(projectID)
	return s.projectWatches().Stop(ctx, projectID)
}

// SuspendProjectWatch closes binding admission and drains callbacks until resume.
func (s *Watch) SuspendProjectWatch(ctx context.Context, projectID string) (func(), error) {
	s.watchBindingMu.Lock()
	if s.suspendedWatches == nil {
		s.suspendedWatches = make(map[string]int)
	}
	s.suspendedWatches[projectID]++
	s.clearProjectWatchCoverage(projectID)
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
	return resume, s.projectWatches().Stop(ctx, projectID)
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
