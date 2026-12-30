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

// projectWatchState unifies parking, suspension, pending starts, and fencing
// epochs for a project watch under watchBindingMu.
type projectWatchState struct {
	epoch        uint64
	parked       bool
	suspended    int
	pendingStart bool
}

type watchStartAdmission int

const (
	watchStartRejected watchStartAdmission = iota
	watchStartDeferred
	watchStartAdmitted
)

func projectDefinitelyDeleted(err error) bool {
	return errors.Is(err, project.ErrNotFound)
}

func (s *Watch) watchStateLocked(projectID string) *projectWatchState {
	if s.watchStates == nil {
		s.watchStates = make(map[string]*projectWatchState)
	}
	st := s.watchStates[projectID]
	if st == nil {
		st = &projectWatchState{}
		s.watchStates[projectID] = st
	}
	return st
}

func (s *Watch) watchBlockedLocked(projectID string) bool {
	if s.hasDrainingProjectWorkLocked(projectID) {
		return true
	}
	st := s.watchStates[projectID]
	return st != nil && (st.parked || st.suspended > 0)
}

func (s *Watch) watchBlockedForEpochLocked(projectID string, attemptEpoch uint64) bool {
	if s.hasDrainingProjectWorkLocked(projectID) {
		return true
	}
	st := s.watchStates[projectID]
	if st == nil {
		return attemptEpoch != 0
	}
	return st.parked || st.suspended > 0 || st.epoch != attemptEpoch
}

func (s *Watch) activeWatchEpoch(projectID string) (uint64, bool) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if s.watchBlockedLocked(projectID) {
		return 0, false
	}
	if st := s.watchStates[projectID]; st != nil {
		return st.epoch, true
	}
	return 0, true
}

func (s *Watch) admitWatchStart(projectID string, reactivate bool) (watchStartAdmission, uint64) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	st := s.watchStates[projectID]
	if !reactivate {
		if st != nil && st.parked {
			return watchStartRejected, 0
		}
	} else {
		st = s.watchStateLocked(projectID)
		if st.parked {
			st.parked = false
			st.epoch++
		}
	}
	if s.hasDrainingProjectWorkLocked(projectID) || (st != nil && st.suspended > 0) {
		if st == nil {
			st = s.watchStateLocked(projectID)
		}
		st.pendingStart = true
		return watchStartDeferred, st.epoch
	}
	if st == nil {
		return watchStartAdmitted, 0
	}
	return watchStartAdmitted, st.epoch
}

func (s *Watch) confirmWatchStart(projectID string, attemptEpoch uint64) (watchStartAdmission, uint64) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	st := s.watchStates[projectID]
	if st != nil && st.parked {
		return watchStartRejected, 0
	}
	if s.hasDrainingProjectWorkLocked(projectID) || (st != nil && st.suspended > 0) {
		if st == nil {
			st = s.watchStateLocked(projectID)
		}
		st.pendingStart = true
		return watchStartDeferred, st.epoch
	}
	var curEpoch uint64
	if st != nil {
		curEpoch = st.epoch
	}
	if curEpoch != attemptEpoch {
		return watchStartRejected, 0
	}
	return watchStartAdmitted, curEpoch
}

func (s *Watch) takePendingWatchStartLocked(projectID string) (uint64, bool) {
	if s.hasDrainingProjectWorkLocked(projectID) {
		return 0, false
	}
	st := s.watchStates[projectID]
	if st == nil || st.parked || st.suspended > 0 || !st.pendingStart {
		return 0, false
	}
	st.pendingStart = false
	return st.epoch, true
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
	pendingEpoch, startPending := s.takePendingWatchStartLocked(draining.projectID)
	s.watchBindingMu.Unlock()
	if startPending {
		s.enqueueSourceWatchForEpoch(context.Background(), draining.projectID, 0, pendingEpoch)
	}
}

func (s *Watch) beginProjectWatchWork(parent context.Context, projectID string) (context.Context, func(), error) {
	watchCtx, finishWatch, err := s.watchWork.Begin(context.WithoutCancel(parent))
	if err != nil {
		return nil, nil, err
	}
	s.watchBindingMu.Lock()
	if s.watchBlockedLocked(projectID) {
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

func (s *Watch) bindWorkspaceWatchForEpoch(ctx context.Context, p *project.Project, attemptEpoch uint64) (bound bool, active bool, state *projectWatchCoverage, boundGen uint64) {
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	if s.watchBlockedForEpochLocked(p.ID, attemptEpoch) {
		return false, false, nil, 0
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration {
		if projectDefinitelyDeleted(err) {
			delete(s.watchStates, p.ID)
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
	if s == nil || p == nil || s.ProjectRegistry == nil || ctx.Err() != nil {
		return false
	}
	s.watchBindingMu.Lock()
	blocked := s.watchBlockedLocked(p.ID)
	s.watchBindingMu.Unlock()
	if blocked {
		return false
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration || ctx.Err() != nil {
		return false
	}
	s.watchBindingMu.Lock()
	blocked = s.watchBlockedLocked(p.ID)
	s.watchBindingMu.Unlock()
	return !blocked
}

func (s *Watch) watchBindingCurrentForEpoch(ctx context.Context, p *project.Project, attemptEpoch uint64) bool {
	if s == nil || p == nil || s.ProjectRegistry == nil || ctx.Err() != nil {
		return false
	}
	s.watchBindingMu.Lock()
	blocked := s.watchBlockedForEpochLocked(p.ID, attemptEpoch)
	s.watchBindingMu.Unlock()
	if blocked {
		return false
	}
	current, err := s.ProjectRegistry.Get(ctx, p.ID)
	if err != nil || current == nil || current.RootsGeneration != p.RootsGeneration || ctx.Err() != nil {
		return false
	}
	s.watchBindingMu.Lock()
	blocked = s.watchBlockedForEpochLocked(p.ID, attemptEpoch)
	s.watchBindingMu.Unlock()
	return !blocked
}

func (s *Watch) retireProjectWatchLifecycle(projectID string) {
	if s == nil || projectID == "" {
		return
	}
	s.watchBindingMu.Lock()
	if st := s.watchStates[projectID]; st != nil {
		if st.suspended == 0 && !s.hasDrainingProjectWorkLocked(projectID) {
			delete(s.watchStates, projectID)
		} else {
			st.pendingStart = false
		}
	}
	s.watchBindingMu.Unlock()
}

// RebindProjectWatch updates an active project watch to the project's current
// roots without interrupting surviving roots, or stops it when no roots remain.
func (s *Watch) RebindProjectWatch(ctx context.Context, p *project.Project) error {
	if p == nil {
		return nil
	}
	if len(p.Roots) == 0 {
		return s.stopAndDrainProjectWatch(ctx, p.ID)
	}
	s.watchBindingMu.Lock()
	defer s.watchBindingMu.Unlock()
	s.retainProjectWatchCoverageRoots(p.ID, p.Roots)
	if s.watchBlockedLocked(p.ID) {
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

func (s *Watch) stopAndDrainProjectWatch(ctx context.Context, projectID string) error {
	resume, err := s.SuspendProjectWatch(ctx, projectID)
	resume()
	return err
}

// StopProjectWatch seals project watch work, drains project work and feed
// callbacks, and marks the project parked until an explicit restart.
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
			if st := s.watchStates[projectID]; st != nil && st.suspended == 0 && !s.hasDrainingProjectWorkLocked(projectID) {
				delete(s.watchStates, projectID)
			} else if st != nil {
				st.parked = true
				st.pendingStart = false
				st.epoch++
			}
		} else {
			st := s.watchStateLocked(projectID)
			st.parked = true
			st.pendingStart = false
			st.epoch++
		}
		s.watchBindingMu.Unlock()
	}
	return s.stopAndDrainProjectWatch(ctx, projectID)
}

// SuspendProjectWatch closes binding admission, drains project watch work, and
// stops the project's watch callbacks until resume.
func (s *Watch) SuspendProjectWatch(ctx context.Context, projectID string) (func(), error) {
	s.watchBindingMu.Lock()
	st := s.watchStateLocked(projectID)
	st.suspended++
	st.epoch++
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
		retired := false
		if s.ProjectRegistry != nil {
			if _, err := s.ProjectRegistry.Get(context.Background(), projectID); projectDefinitelyDeleted(err) {
				retired = true
			}
		}
		var pendingEpoch uint64
		var startPending bool
		s.watchBindingMu.Lock()
		if st := s.watchStates[projectID]; st != nil {
			if st.suspended <= 1 {
				st.suspended = 0
			} else {
				st.suspended--
			}
			if retired {
				st.pendingStart = false
				if st.suspended == 0 && !s.hasDrainingProjectWorkLocked(projectID) {
					delete(s.watchStates, projectID)
				}
			} else {
				pendingEpoch, startPending = s.takePendingWatchStartLocked(projectID)
			}
		}
		s.watchBindingMu.Unlock()
		if startPending {
			s.enqueueSourceWatchForEpoch(context.Background(), projectID, 0, pendingEpoch)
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
