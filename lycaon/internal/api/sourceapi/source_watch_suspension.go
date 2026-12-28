package sourceapi

import (
	"context"
	"errors"
	"sync"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcefeed"
)

func projectDefinitelyDeleted(err error) bool {
	return errors.Is(err, project.ErrNotFound)
}

func (s *Watch) bindWorkspaceWatchForEpoch(ctx context.Context, p *project.Project, attemptEpoch uint64) (bound bool, active bool, state *projectWatchCoverage, boundGen uint64) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if s.suspendedWatches[p.ID] > 0 || s.watchStopped[p.ID] || s.watchLifecycleEpoch[p.ID] != attemptEpoch {
		return false, false, nil, 0
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration {
		if projectDefinitelyDeleted(err) {
			delete(s.watchStopped, p.ID)
			delete(s.watchLifecycleEpoch, p.ID)
		}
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
	if s == nil || p == nil || s.ProjectRegistry == nil {
		return false
	}
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if s.suspendedWatches[p.ID] > 0 || s.watchStopped[p.ID] {
		return false
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	return err == nil && current != nil && current.RootsGeneration == p.RootsGeneration
}

func (s *Watch) watchBindingCurrentForEpoch(ctx context.Context, p *project.Project, attemptEpoch uint64) bool {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if s.suspendedWatches[p.ID] > 0 || s.watchStopped[p.ID] || s.watchLifecycleEpoch[p.ID] != attemptEpoch {
		return false
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	return err == nil && current != nil && current.RootsGeneration == p.RootsGeneration
}

func (s *Watch) retireProjectWatchLifecycle(projectID string) {
	if s == nil || projectID == "" {
		return
	}
	s.watchBindingMu.Lock()
	delete(s.watchStopped, projectID)
	delete(s.watchLifecycleEpoch, projectID)
	s.watchBindingMu.Unlock()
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
	if s.suspendedWatches[p.ID] > 0 || s.watchStopped[p.ID] {
		return nil
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration {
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
	if projectID != "" {
		retired := false
		if s.ProjectRegistry != nil {
			if _, err := s.ProjectRegistry.Get(ctx, projectID); projectDefinitelyDeleted(err) {
				retired = true
			}
		}
		s.watchBindingMu.Lock()
		if retired {
			delete(s.watchStopped, projectID)
			delete(s.watchLifecycleEpoch, projectID)
		} else {
			if s.watchStopped == nil {
				s.watchStopped = make(map[string]bool)
			}
			if s.watchLifecycleEpoch == nil {
				s.watchLifecycleEpoch = make(map[string]uint64)
			}
			s.watchStopped[projectID] = true
			s.watchLifecycleEpoch[projectID]++
		}
		s.clearProjectWatchCoverage(projectID)
		s.watchBindingMu.Unlock()
	}
	return sourcefeed.StopProjectWatch(ctx, projectID)
}

// SuspendProjectWatch closes binding admission and drains callbacks until resume.
func (s *Watch) SuspendProjectWatch(ctx context.Context, projectID string) (func(), error) {
	s.watchBindingMu.Lock()
	if s.suspendedWatches == nil {
		s.suspendedWatches = make(map[string]int)
	}
	if s.watchLifecycleEpoch == nil {
		s.watchLifecycleEpoch = make(map[string]uint64)
	}
	s.suspendedWatches[projectID]++
	s.watchLifecycleEpoch[projectID]++
	s.clearProjectWatchCoverage(projectID)
	s.watchBindingMu.Unlock()
	resume := sync.OnceFunc(func() {
		retired := false
		if s.ProjectRegistry != nil {
			if _, err := s.ProjectRegistry.Get(context.Background(), projectID); projectDefinitelyDeleted(err) {
				retired = true
			}
		}
		s.watchBindingMu.Lock()
		defer s.watchBindingMu.Unlock()
		if s.suspendedWatches[projectID] <= 1 {
			delete(s.suspendedWatches, projectID)
		} else {
			s.suspendedWatches[projectID]--
		}
		if retired {
			delete(s.watchStopped, projectID)
			delete(s.watchLifecycleEpoch, projectID)
		}
	})
	return resume, sourcefeed.StopProjectWatch(ctx, projectID)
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
