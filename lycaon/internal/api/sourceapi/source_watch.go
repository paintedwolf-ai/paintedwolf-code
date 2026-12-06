package sourceapi

import (
	"context"
	"path/filepath"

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
}

// CatalogSnapshotFunc reads a complete directory list for watch seeding.
type CatalogSnapshotFunc func(ctx context.Context, projectID string, roots []sourcecatalog.Root) (sourcecatalog.Snapshot, error)

func (s *Watch) ScheduleSourceWatch(parent context.Context, projectID string) {
	if projectID == "" {
		return
	}
	p, err := s.ProjectRegistry.Get(parent, projectID)
	if err != nil || p == nil {
		return
	}
	s.sourceWatchMu.Lock()
	if s.sourceWatchJobs == nil {
		s.sourceWatchJobs = make(map[string]*sourceWatchJob)
	}
	if active := s.sourceWatchJobs[projectID]; active != nil {
		if p.RootsGeneration > active.requestedGeneration {
			active.requestedGeneration = p.RootsGeneration
		}
		s.sourceWatchMu.Unlock()
		return
	}
	job := &sourceWatchJob{requestedGeneration: p.RootsGeneration}
	s.sourceWatchJobs[projectID] = job
	s.sourceWatchMu.Unlock()
	s.background.Go(parent, func(ctx context.Context) {
		for {
			appliedGeneration, exists := s.EnsureSourceWatch(ctx, projectID)
			s.sourceWatchMu.Lock()
			settled := !exists || job.requestedGeneration <= appliedGeneration
			if settled {
				delete(s.sourceWatchJobs, projectID)
			}
			s.sourceWatchMu.Unlock()
			if settled {
				return
			}
		}
	})
}

// Bind the watcher before the catalog walk begins.
func (s *Watch) EnsureSourceWatch(ctx context.Context, projectID string) (int, bool) {
	p, err := s.ProjectRegistry.Get(ctx, projectID)
	if err != nil || p == nil {
		return 0, false
	}
	s.ensureWorkspaceWatch(ctx, p)
	if s.StartCredentialIndex != nil {
		s.StartCredentialIndex(projectID)
	}
	return p.RootsGeneration, true
}

func (s *Watch) ensureWorkspaceWatch(ctx context.Context, p *project.Project) bool {
	ctx, finish, err := s.watchWork.Begin(ctx)
	if err != nil {
		return false
	}
	defer finish()
	uncovered := uncoveredWorkspaceRoots(p)
	bound := s.bindWorkspaceWatch(ctx, p)
	if bound {
		resyncUncoveredRoots(ctx, uncovered)
		s.scheduleWorkspaceInventory(ctx, p)
		s.RevalidateEditorDocuments(ctx, p, sourcefeed.ExternalBatch{Resync: true})
	}
	s.seedSourceWatch(ctx, p)
	s.publishWatchCoverageChanges(ctx, p)
	return bound
}

func watchCoverageKey(projectID, rootPath string) string {
	return projectID + "\x00" + filepath.Clean(rootPath)
}

func watchCoverageDegraded(c wire.SourceWatchCoverage) bool {
	return c.State != wire.SourceWatchLive || c.WatchLimitReached || c.UnwatchedDirectories > 0
}

// publishWatchCoverageChanges emits a project-scoped resync signal whenever
// any attached root's observable watch coverage transitions (including root
// enrollment failure, background seeding ENOSPC, or recovery to live), while
// suppressing duplicate notifications for unchanged coverage.
func (s *Watch) publishWatchCoverageChanges(ctx context.Context, p *project.Project) bool {
	if p == nil || len(p.Roots) == 0 || ctx.Err() != nil {
		return false
	}
	coverageOf := s.CoverageForRoot
	if coverageOf == nil {
		coverageOf = repochange.Coverage
	}
	changed := false
	s.sourceWatchMu.Lock()
	if s.lastWatchCoverage == nil {
		s.lastWatchCoverage = make(map[string]wire.SourceWatchCoverage)
	}
	for _, r := range p.Roots {
		key := watchCoverageKey(p.ID, r.Path)
		current := SourceWatchCoverageDTO(coverageOf(r.Path))
		prev, seen := s.lastWatchCoverage[key]
		if (!seen && watchCoverageDegraded(current)) || (seen && current != prev) {
			changed = true
		}
		s.lastWatchCoverage[key] = current
	}
	s.sourceWatchMu.Unlock()
	if !changed {
		return false
	}
	_ = sourcefeed.PublishWorkspaceResync(ctx, p.ID, p.WorkspaceID())
	return true
}

// Platforms with per-directory watches need the catalog to complete coverage.
func (s *Watch) seedSourceWatch(ctx context.Context, p *project.Project) {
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
	// Seed each root once with its complete directory list.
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
	sourcefeed.SeedProjectWatch(ctx, p.ID, seeds)
}

// observeWorkspaceChanges reconciles a batch before the watcher publishes it:
// the ledger records the named paths, then open documents fold in the bytes.
// A window the watcher could not name needs the full inventory pass, which
// runs on its own.
func (s *Watch) observeWorkspaceChanges(ctx context.Context, p *project.Project, batch sourcefeed.ExternalBatch) {
	if s.Git != nil && (batch.Resync || batch.HeadMoved) {
		s.Git.ScheduleWorktreeRefresh(ctx, p.ID)
	}
	if batch.Resync || batch.HeadMoved || len(batch.Changes) == 0 {
		s.scheduleWorkspaceInventory(ctx, p)
	} else {
		s.observeLedgerPaths(ctx, p, batch)
	}
	s.RevalidateEditorDocuments(ctx, p, batch)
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
