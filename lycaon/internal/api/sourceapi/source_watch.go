package sourceapi

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type sourceWatchJob struct {
	requestedGeneration int
	requestedEpoch      uint64
}

// CatalogSnapshotFunc reads a complete directory list for watch seeding.
type CatalogSnapshotFunc func(ctx context.Context, projectID string, roots []sourcecatalog.Root) (sourcecatalog.Snapshot, error)

func (s *Watch) ScheduleSourceWatch(parent context.Context, projectID string) {
	s.scheduleSourceWatch(parent, projectID, true)
}

// ScheduleSourceWatchIfActive schedules workspace watching only when the
// project is not parked, deferring admission if suspension or draining is in
// flight.
func (s *Watch) ScheduleSourceWatchIfActive(parent context.Context, projectID string) bool {
	return s.scheduleSourceWatch(parent, projectID, false)
}

type watchStartOutcome int

const (
	watchStartOutcomeBound watchStartOutcome = iota
	watchStartOutcomeGenerationStale
	watchStartOutcomeReadFailed
	watchStartOutcomeParkedOrSuspended
	watchStartOutcomeProjectGone
)

func (s *Watch) scheduleSourceWatch(parent context.Context, projectID string, reactivate bool) bool {
	if projectID == "" {
		return false
	}
	admission, epoch, parkCount := s.admitWatchStart(projectID, reactivate)
	switch admission {
	case watchStartRejected:
		return false
	case watchStartDeferred:
		return true
	case watchStartAdmitted, watchStartEpochChanged:
	}
	for {
		p, err := s.ProjectRegistry.Get(parent, projectID)
		if err != nil || p == nil {
			if projectDefinitelyDeleted(err) {
				s.retireProjectWatchLifecycle(projectID)
			}
			return false
		}
		confirmed, confirmedEpoch, confirmedParkCount := s.confirmWatchStart(projectID, epoch, parkCount, reactivate)
		switch confirmed {
		case watchStartRejected:
			return false
		case watchStartDeferred:
			return true
		case watchStartEpochChanged:
			if parent.Err() != nil {
				return false
			}
			epoch = confirmedEpoch
			parkCount = confirmedParkCount
			continue
		case watchStartAdmitted:
		}
		return s.enqueueSourceWatchForEpoch(parent, projectID, p.RootsGeneration, confirmedEpoch)
	}
}

func (s *Watch) enqueueSourceWatchForEpoch(parent context.Context, projectID string, requestedGeneration int, epoch uint64) bool {
	s.sourceWatchMu.Lock()
	if s.sourceWatchJobs == nil {
		s.sourceWatchJobs = make(map[string]*sourceWatchJob)
	}
	if active := s.sourceWatchJobs[projectID]; active != nil {
		if requestedGeneration > active.requestedGeneration {
			active.requestedGeneration = requestedGeneration
		}
		if epoch > active.requestedEpoch {
			active.requestedEpoch = epoch
		}
		s.sourceWatchMu.Unlock()
		return true
	}
	job := &sourceWatchJob{
		requestedGeneration: requestedGeneration,
		requestedEpoch:      epoch,
	}
	s.sourceWatchJobs[projectID] = job
	s.sourceWatchMu.Unlock()
	s.background.Go(parent, func(ctx context.Context) {
		for {
			s.sourceWatchMu.Lock()
			attemptEpoch := job.requestedEpoch
			attemptGeneration := job.requestedGeneration
			s.sourceWatchMu.Unlock()

			appliedGeneration, outcome := s.ensureSourceWatchForEpoch(ctx, projectID, attemptEpoch)
			var settled bool
			switch outcome {
			case watchStartOutcomeBound:
				s.sourceWatchMu.Lock()
				settled = job.requestedGeneration <= appliedGeneration && job.requestedEpoch <= attemptEpoch
				if settled {
					delete(s.sourceWatchJobs, projectID)
				}
				s.sourceWatchMu.Unlock()
			case watchStartOutcomeGenerationStale:
				if ctx.Err() != nil {
					s.sourceWatchMu.Lock()
					delete(s.sourceWatchJobs, projectID)
					s.sourceWatchMu.Unlock()
					return
				}
				if curEpoch, ok := s.activeWatchEpoch(projectID); ok && curEpoch > attemptEpoch {
					s.sourceWatchMu.Lock()
					if curEpoch > job.requestedEpoch {
						job.requestedEpoch = curEpoch
					}
					s.sourceWatchMu.Unlock()
				}
			case watchStartOutcomeReadFailed:
				s.sourceWatchMu.Lock()
				settled = job.requestedGeneration <= attemptGeneration && job.requestedEpoch <= attemptEpoch
				if settled {
					delete(s.sourceWatchJobs, projectID)
				}
				s.sourceWatchMu.Unlock()
			case watchStartOutcomeParkedOrSuspended:
				if ctx.Err() == nil {
					if curEpoch, ok := s.activeWatchEpoch(projectID); ok && curEpoch > attemptEpoch {
						s.sourceWatchMu.Lock()
						if curEpoch > job.requestedEpoch {
							job.requestedEpoch = curEpoch
						}
						s.sourceWatchMu.Unlock()
						continue
					}
				}
				s.sourceWatchMu.Lock()
				settled = job.requestedEpoch <= attemptEpoch
				if settled {
					delete(s.sourceWatchJobs, projectID)
				}
				s.sourceWatchMu.Unlock()
			case watchStartOutcomeProjectGone:
				s.sourceWatchMu.Lock()
				settled = job.requestedEpoch <= attemptEpoch
				if settled {
					delete(s.sourceWatchJobs, projectID)
				}
				s.sourceWatchMu.Unlock()
			}
			if settled {
				return
			}
		}
	})
	return true
}

// ScheduleDegradedWatchRecovery re-schedules workspace watch enrollment only
// when the project binding is current (not suspended or detached) and at least
// one attached root currently reports degraded coverage (such as watch-limit
// exhaustion or truncation), avoiding redundant work on live or retired roots.
func (s *Watch) ScheduleDegradedWatchRecovery(parent context.Context, p *project.Project) bool {
	if s == nil || p == nil || len(p.Roots) == 0 || parent.Err() != nil {
		return false
	}
	if !s.watchBindingCurrent(parent, p) {
		return false
	}
	coverageOf := s.CoverageForRoot
	if coverageOf == nil {
		coverageOf = repochange.Coverage
	}
	degraded := false
	for _, r := range p.Roots {
		if watchCoverageDegraded(SourceWatchCoverageDTO(coverageOf(r.Path))) {
			degraded = true
			break
		}
	}
	if !degraded {
		return false
	}
	return s.scheduleSourceWatch(context.WithoutCancel(parent), p.ID, false)
}

// Bind the watcher before the catalog walk begins.
func (s *Watch) EnsureSourceWatch(ctx context.Context, projectID string) (int, bool) {
	epoch, ok := s.activeWatchEpoch(projectID)
	if !ok {
		return 0, false
	}
	gen, outcome := s.ensureSourceWatchForEpoch(ctx, projectID, epoch)
	return gen, outcome == watchStartOutcomeBound
}

func (s *Watch) ensureSourceWatchForEpoch(ctx context.Context, projectID string, attemptEpoch uint64) (int, watchStartOutcome) {
	p, err := s.ProjectRegistry.Get(ctx, projectID)
	if err != nil || p == nil {
		s.clearProjectWatchCoverage(projectID)
		if projectDefinitelyDeleted(err) {
			s.retireProjectWatchLifecycle(projectID)
			return 0, watchStartOutcomeProjectGone
		}
		return 0, watchStartOutcomeReadFailed
	}
	_, outcome := s.ensureWorkspaceWatchForEpoch(ctx, p, attemptEpoch)
	if outcome != watchStartOutcomeBound {
		return 0, outcome
	}
	if s.StartCredentialIndex != nil {
		s.StartCredentialIndex(projectID)
	}
	return p.RootsGeneration, watchStartOutcomeBound
}

func (s *Watch) ensureWorkspaceWatch(ctx context.Context, p *project.Project) bool {
	if p == nil {
		return false
	}
	epoch, ok := s.activeWatchEpoch(p.ID)
	if !ok {
		return false
	}
	bound, _ := s.ensureWorkspaceWatchForEpoch(ctx, p, epoch)
	return bound
}

func (s *Watch) ensureWorkspaceWatchForEpoch(ctx context.Context, p *project.Project, attemptEpoch uint64) (bool, watchStartOutcome) {
	ctx, finish, err := s.watchWork.Begin(ctx)
	if err != nil {
		return false, watchStartOutcomeParkedOrSuspended
	}
	defer finish()
	uncovered := uncoveredWorkspaceRoots(p)
	bound, outcome, covState, boundGen := s.bindWorkspaceWatchForEpoch(ctx, p, attemptEpoch)
	if outcome != watchStartOutcomeBound {
		return false, outcome
	}
	if bound {
		resyncUncoveredRoots(ctx, uncovered)
		s.scheduleWorkspaceInventory(ctx, p)
		s.RevalidateEditorDocuments(ctx, p, sourcefeed.ExternalBatch{Resync: true})
	}
	s.publishWatchCoverageChangesForState(ctx, p, covState, boundGen)
	s.seedSourceWatch(ctx, p, attemptEpoch)
	s.publishWatchCoverageChangesForState(ctx, p, covState, boundGen)
	return bound, watchStartOutcomeBound
}

type projectWatchCoverage struct {
	publishMu  sync.Mutex
	generation uint64
	roots      map[string]wire.SourceWatchCoverage
}

func watchCoverageDegraded(c wire.SourceWatchCoverage) bool {
	return c.State != wire.SourceWatchLive || c.WatchLimitReached || c.UnwatchedDirectories > 0
}

func (s *Watch) bindWatchCoverageState(projectID string, active []project.Root) (*projectWatchCoverage, uint64) {
	keep := make(map[string]struct{}, len(active))
	for _, r := range active {
		keep[filepath.Clean(r.Path)] = struct{}{}
	}
	s.sourceWatchMu.Lock()
	defer s.sourceWatchMu.Unlock()
	if s.watchCoverage == nil {
		s.watchCoverage = make(map[string]*projectWatchCoverage)
	}
	state := s.watchCoverage[projectID]
	if state == nil {
		state = &projectWatchCoverage{roots: make(map[string]wire.SourceWatchCoverage)}
		s.watchCoverage[projectID] = state
	} else {
		for path := range state.roots {
			if _, ok := keep[path]; !ok {
				delete(state.roots, path)
			}
		}
	}
	return state, state.generation
}

func (s *Watch) clearProjectWatchCoverage(projectID string) {
	if s == nil || projectID == "" {
		return
	}
	s.sourceWatchMu.Lock()
	defer s.sourceWatchMu.Unlock()
	if state := s.watchCoverage[projectID]; state != nil {
		state.generation++
		state.roots = nil
		delete(s.watchCoverage, projectID)
	}
}

func (s *Watch) retainProjectWatchCoverageRoots(projectID string, active []project.Root) {
	if s == nil || projectID == "" {
		return
	}
	if len(active) == 0 {
		s.clearProjectWatchCoverage(projectID)
		return
	}
	keep := make(map[string]struct{}, len(active))
	for _, r := range active {
		keep[filepath.Clean(r.Path)] = struct{}{}
	}
	s.sourceWatchMu.Lock()
	defer s.sourceWatchMu.Unlock()
	state := s.watchCoverage[projectID]
	if state == nil {
		return
	}
	for path := range state.roots {
		if _, ok := keep[path]; !ok {
			delete(state.roots, path)
		}
	}
	state.generation++
}

func (s *Watch) clearAllWatchCoverage() {
	if s == nil {
		return
	}
	s.sourceWatchMu.Lock()
	defer s.sourceWatchMu.Unlock()
	for _, state := range s.watchCoverage {
		state.generation++
		state.roots = nil
	}
	s.watchCoverage = nil
}

// publishWatchCoverageChangesForState emits a project-scoped resync signal
// whenever any attached root's observable watch coverage transitions
// (including root enrollment failure, background seeding ENOSPC, or recovery
// to live), while suppressing duplicate notifications, serializing concurrent
// observations per project, and committing state only after durable
// publication succeeds for the bound coverage generation.
func (s *Watch) publishWatchCoverageChangesForState(ctx context.Context, p *project.Project, state *projectWatchCoverage, boundGen uint64) {
	if p == nil || len(p.Roots) == 0 || state == nil || ctx.Err() != nil {
		return
	}
	state.publishMu.Lock()
	defer state.publishMu.Unlock()
	if ctx.Err() != nil || !s.watchBindingCurrent(ctx, p) {
		return
	}
	s.sourceWatchMu.Lock()
	stale := s.watchCoverage[p.ID] != state || state.generation != boundGen
	s.sourceWatchMu.Unlock()
	if stale {
		return
	}
	coverageOf := s.CoverageForRoot
	if coverageOf == nil {
		coverageOf = repochange.Coverage
	}
	sampled := make(map[string]wire.SourceWatchCoverage, len(p.Roots))
	for _, r := range p.Roots {
		sampled[filepath.Clean(r.Path)] = SourceWatchCoverageDTO(coverageOf(r.Path))
	}

	s.sourceWatchMu.Lock()
	if s.watchCoverage[p.ID] != state || state.generation != boundGen {
		s.sourceWatchMu.Unlock()
		return
	}
	changed := false
	for path, current := range sampled {
		prev, seen := state.roots[path]
		if (!seen && watchCoverageDegraded(current)) || (seen && current != prev) {
			changed = true
			break
		}
	}
	if !changed {
		if state.roots == nil {
			state.roots = make(map[string]wire.SourceWatchCoverage, len(sampled))
		}
		for path, current := range sampled {
			state.roots[path] = current
		}
		s.sourceWatchMu.Unlock()
		return
	}
	s.sourceWatchMu.Unlock()

	if err := sourcefeed.PublishWorkspaceResync(ctx, p.ID, p.WorkspaceID()); err != nil {
		return
	}

	if !s.watchBindingCurrent(ctx, p) {
		return
	}
	s.sourceWatchMu.Lock()
	if s.watchCoverage[p.ID] == state && state.generation == boundGen {
		if state.roots == nil {
			state.roots = make(map[string]wire.SourceWatchCoverage, len(sampled))
		}
		for path, current := range sampled {
			state.roots[path] = current
		}
	}
	s.sourceWatchMu.Unlock()
}

// Platforms with per-directory watches register folders in the order of the catalog.
func (s *Watch) seedSourceWatch(ctx context.Context, p *project.Project, attemptEpoch uint64) {
	needsSeed := s.WatchNeedsSeed
	if needsSeed == nil {
		needsSeed = sourcefeed.WatchNeedsSeed
	}
	var pending []project.Root
	for _, r := range p.Roots {
		if needsSeed(r.Path) {
			pending = append(pending, r)
		}
	}
	if len(pending) == 0 {
		return
	}
	catalogRoots := make([]sourcecatalog.Root, 0, len(pending))
	for _, r := range pending {
		catalogRoots = append(catalogRoots, sourcecatalog.Root{ID: r.ID, Path: r.Path})
	}
	snapshot := s.CatalogSnapshot
	if snapshot == nil {
		snapshot = sourcecatalog.Process().Snapshot
	}
	// The list only orders the registration: without one the watch reads the folders itself.
	catalog, err := snapshot(ctx, p.ID, catalogRoots)
	if err != nil {
		return
	}
	seeds := make([]sourcefeed.RootSeed, 0, len(pending))
	for _, r := range pending {
		seed := sourcefeed.RootSeed{Path: r.Path}
		for _, dir := range catalog.Directories(r.ID, ".") {
			entries, _ := catalog.Listing(r.ID, dir.Path)
			seed.Directories = append(seed.Directories, sourcefeed.DirectorySpec{
				Path: filepath.Join(r.Path, filepath.FromSlash(dir.Path)), EntryCount: len(entries),
			})
		}
		seeds = append(seeds, seed)
	}
	if !s.watchBindingCurrentForEpoch(ctx, p, attemptEpoch) {
		return
	}
	sourcefeed.SeedProjectWatch(ctx, p.ID, seeds)
}

// observeWorkspaceChanges reconciles a batch before the watcher publishes it:
// the ledger records the named paths, then open documents fold in the bytes.
// A window the watcher could not name, or a checkout at another Git position,
// needs the full inventory pass, which runs on its own.
func (s *Watch) observeWorkspaceChanges(ctx context.Context, p *project.Project, batch sourcefeed.ExternalBatch) {
	if s.Git != nil && (batch.Resync || batch.GitChanged()) {
		s.Git.ScheduleWorktreeRefresh(ctx, p.ID)
	}
	if batch.LeavesTree() {
		return
	}
	if batch.Resync || batch.HeadMoved && s.headMovedSincePass(ctx, p) {
		s.scheduleWorkspaceInventory(ctx, p)
	} else {
		s.observeLedgerPaths(ctx, p, batch)
	}
	s.RevalidateEditorDocuments(ctx, p, batch)
}

func (s *Watch) headMovedSincePass(ctx context.Context, p *project.Project) bool {
	return s.SourceInventory == nil || s.SourceInventory.HeadMovedSincePass(ctx, p.ID, sourceInventoryRequest(p).Roots)
}

func (s *Watch) observeLedgerPaths(ctx context.Context, p *project.Project, batch sourcefeed.ExternalBatch) {
	if s.SourceInventory == nil {
		return
	}
	refs := make([]sourceledger.PathRef, 0, len(batch.Changes))
	for _, change := range batch.Changes {
		refs = append(refs, sourceledger.PathRef{RootID: change.RootID, Path: change.Path})
	}
	if len(refs) == 0 {
		return
	}
	req := sourceInventoryRequest(p)
	if _, err := s.SourceInventory.ObservePaths(ctx, p.ID, req.Roots, refs); err != nil {
		s.responses.Logger.WarnContext(ctx, "source ledger observe paths", "project_id", p.ID, "err", err)
	}
}

// RevalidateEditorDocuments reconciles the open documents a batch names, or
// every open document when it names none.
func (s *Watch) RevalidateEditorDocuments(ctx context.Context, p *project.Project, batch sourcefeed.ExternalBatch) {
	var selection []editordoc.PathRef
	if !batch.Resync && !batch.HeadMoved {
		selection = make([]editordoc.PathRef, 0, len(batch.Changes))
		for _, change := range batch.Changes {
			selection = append(selection, editordoc.PathRef{RootID: change.RootID, Path: change.Path})
		}
		if len(selection) == 0 {
			return
		}
	}
	if err := s.EditorDocuments.ObserveExternal(ctx, p, selection); err != nil {
		s.responses.Logger.WarnContext(ctx, "editor documents observe external", "project_id", p.ID, "err", err)
	}
}
