package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	catalogdb "github.com/lycaon/lycaon/internal/db"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Cache files are keyed by layout version, schema, and root identity.
const treeGenerationDirName = "tree-v1"

const treeFileSuffix = ".db"

// The WAL retention limit applies after checkpoint reset.
const treeJournalSizeLimit = 64 << 20

// TreeStatus describes the generation available to bounded metadata queries.
type TreeStatus struct {
	// Instance distinguishes file-index incarnations whose revision counters may repeat.
	Instance uint64
	State    State
	Revision uint64
	// Complete means the generation covers every path its budget admitted.
	// Discovery can publish partial generations before completion.
	Complete bool
	// Refreshing means a newer generation is being built behind this one.
	Refreshing  bool
	ValidatedAt time.Time
	Error       string
}

// publishGeneration stamps a generation on the open transaction and commits it.
func publishGeneration(ctx context.Context, tx *sql.Tx, complete bool) (TreeStatus, error) {
	validated := time.Now()
	status := TreeStatus{State: StateReady, Complete: complete, ValidatedAt: validated}
	err := tx.QueryRowContext(ctx,
		`INSERT INTO meta(id,revision,validated,complete) VALUES(1,1,?,?)
		 ON CONFLICT(id) DO UPDATE SET revision=revision+1,validated=excluded.validated,complete=excluded.complete
		 RETURNING revision`, validated.UnixNano(), complete).Scan(&status.Revision)
	if err != nil {
		return TreeStatus{}, err
	}
	return status, tx.Commit()
}

// storeCore shares projection storage, one background reconciliation, and
// watch state for full or incremental refreshes.
type storeCore struct {
	instance  uint64
	projectID string
	mu        storeMutex
	root      Root
	file      string
	status    TreeStatus
	// loading is open while the first opener reads the store's file.
	loading  chan struct{}
	building bool
	// settled means the running pass published its final generation and
	// recorded the epoch that generation observed; nothing newer is pending
	// unless that epoch asked for another pass.
	settled bool
	retired bool
	cancel  context.CancelFunc
	done    chan struct{}
	// readable closes on the first published generation or when reconciliation ends.
	// It is nil once a generation exists.
	readable        chan struct{}
	dirty           map[string]struct{}
	full            bool
	epoch           repochange.Epoch
	epochProbe      repochange.EpochProbe
	coverageChecked time.Time
	lastWatch       repochange.WatchCoverage
	watchSampled    bool
	// A full walk alone can reuse listings from a retired watch.
	invalidateListingsOnGap func()
	// wholeWalk advances only on a complete index discovery. It cannot be
	// extended by persisted metadata or a more recent subtree reconciliation.
	wholeWalk time.Time
	observed  repochange.Epoch
	// swept is the epoch a whole-tree pass began at. That pass, running or
	// published, reflects every change accepted by then.
	swept    repochange.Epoch
	lastUsed time.Time
	// touched records the last retention timestamp written to the file.
	touched time.Time
	// policy is the initial walk policy and is immutable once the store opens.
	policy walkPolicy
}

// projectionStore is one disk-backed view of a root: the shared lifecycle plus
// the projection's own schema, reconciliation, and change filter.
type projectionStore interface {
	core() *storeCore
	// schema is the complete DDL for this projection's file.
	schema() string
	// workKey names this projection's lane in the background broker.
	workKey() string
	// reconcile advances the projection toward the tree as it is now.
	reconcile(ctx context.Context, epoch repochange.Epoch) error
	// scopeChanges drops changed paths this projection does not represent.
	scopeChanges(changed []string) ([]string, bool)
	// contentBuilds lists the content builds included in a drain.
	contentBuilds() []*contentBuild
	// partial allows waiting callers to return after the first published generation.
	// Other projections wait for reconciliation to finish.
	partial() bool
}

func (s *storeCore) core() *storeCore { return s }

const maxPendingTreePaths = 4096

func (s *storeCore) recordChanges(paths []string) {
	if s.full {
		return
	}
	if len(paths) == 0 {
		s.full = true
		s.dirty = nil
		return
	}
	if s.dirty == nil {
		s.dirty = map[string]struct{}{}
	}
	for _, p := range paths {
		if _, exists := s.dirty[p]; exists {
			continue
		}
		if len(s.dirty) == maxPendingTreePaths {
			s.full = true
			s.dirty = nil
			return
		}
		s.dirty[p] = struct{}{}
	}
}

// setStatusLocked releases readers after publication.
func (s *storeCore) setStatusLocked(status TreeStatus) {
	s.status = status
	s.releaseReadableLocked()
}

// publishFinalLocked publishes a pass's final generation together with the
// epoch it observed, so no reader sees the generation without that verdict.
func (s *storeCore) publishFinalLocked(status TreeStatus, epoch repochange.Epoch) {
	s.setStatusLocked(status)
	s.settleEpoch(epoch)
	s.settled = true
}

// refreshingLocked reports whether a generation newer than the published one
// is pending: a requested pass, or a running pass that has not published its last.
func (s *storeCore) refreshingLocked() bool {
	return s.full || len(s.dirty) > 0 || s.publishingLocked()
}

// publishingLocked reports whether a running pass has yet to publish its final
// generation and settle its epoch. Once settled, a change requests its own pass
// even while the running pass finishes its tail.
func (s *storeCore) publishingLocked() bool { return s.building && !s.settled }

// releaseReadableLocked releases first-generation waiters, including when
// reconciliation ends without publishing a generation.
func (s *storeCore) releaseReadableLocked() {
	if s.readable != nil {
		close(s.readable)
		s.readable = nil
	}
}

// takeWork separates pending reconciliation from changes arriving during the
// pass that began at epoch.
func (s *storeCore) takeWork(epoch repochange.Epoch) (bool, []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	full := s.full
	if full {
		s.swept = epoch
	}
	changed := make([]string, 0, len(s.dirty))
	for p := range s.dirty {
		changed = append(changed, p)
	}
	s.full, s.dirty = false, nil
	return full, changed
}

// treeBusyTimeoutMS is how long a tree store writer waits for the lock.
const treeBusyTimeoutMS = 10000

func openTreeDB(ctx context.Context, file string) (*sql.DB, error) {
	return openTreeDBWaiting(ctx, file, treeBusyTimeoutMS)
}

// openTreeDBWaiting opens a tree store whose statements wait busyMS for a lock;
// zero never waits.
func openTreeDBWaiting(ctx context.Context, file string, busyMS int) (*sql.DB, error) {
	holds.filesystemCall()
	u := url.URL{Scheme: "file", Path: file}
	db, err := catalogdb.OpenCatalog(u.String() + fmt.Sprintf("?_pragma=auto_vacuum(INCREMENTAL)&_pragma=recursive_triggers(1)&_pragma=busy_timeout(%d)&_pragma=cache_size(-4096)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=journal_size_limit(%d)&_pragma=temp_store(MEMORY)", busyMS, treeJournalSizeLimit))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err = db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// treeDirPath resolves where generations live: the test override, else the
// catalog cache under the engine config root.
func (c *TreeStores) treeDirPath() (string, error) {
	if c.treeDir != "" {
		return c.treeDir, nil
	}
	base, err := configdir.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(enginepaths.SourceCatalogCacheRootUnder(base), treeGenerationDirName), nil
}

// A store without a published generation remains warming.
func loadStore(ctx context.Context, s projectionStore) error {
	status, err := readStoreStatus(ctx, s)
	if err == nil {
		s.core().status = status
	}
	return err
}

// readStoreStatus reads a store's published generation from its file.
func readStoreStatus(ctx context.Context, s projectionStore) (TreeStatus, error) {
	db, err := openTreeDB(ctx, s.core().file)
	if err != nil {
		return TreeStatus{}, err
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(ctx, s.schema()); err != nil {
		return TreeStatus{}, err
	}
	var revision uint64
	var validated int64
	var complete bool
	err = db.QueryRowContext(ctx, "SELECT revision, validated, complete FROM meta WHERE id=1").Scan(&revision, &validated, &complete)
	if errors.Is(err, sql.ErrNoRows) {
		return TreeStatus{State: StateWarming}, nil
	}
	if err != nil {
		return TreeStatus{}, err
	}
	return TreeStatus{State: StateReady, Revision: revision, Complete: complete, ValidatedAt: time.Unix(0, validated)}, nil
}

// readTx pins one read-only transaction against the published generation.
func (s *storeCore) readTx(ctx context.Context, status TreeStatus) (*sql.DB, *sql.Tx, TreeStatus, error) {
	u := url.URL{Scheme: "file", Path: s.file}
	db, err := catalogdb.OpenCatalog(u.String() + "?mode=ro&_pragma=query_only(1)&_pragma=busy_timeout(1000)&_pragma=cache_size(-4096)")
	if err != nil {
		return nil, nil, status, err
	}
	db.SetMaxOpenConns(1)
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		_ = db.Close()
		return nil, nil, status, err
	}
	var validated int64
	if err = tx.QueryRowContext(ctx, "SELECT revision, validated, complete FROM meta WHERE id=1").
		Scan(&status.Revision, &validated, &status.Complete); err != nil {
		_ = tx.Rollback()
		_ = db.Close()
		return nil, nil, status, err
	}
	status.ValidatedAt = time.Unix(0, validated)
	return db, tx, status, nil
}

// openStore refreshes a projection and reports whether a generation is readable.
// Wait limits the caller's wait without canceling the shared build.
func openStore(ctx context.Context, s projectionStore, wait time.Duration, broker *backgroundwork.Broker) (TreeStatus, error) {
	core := s.core()
	workcount.LockCounted(ctx, &core.mu)
	// The first opener reads the store's file with the store unlocked; others
	// see it warming, or wait for the read when they asked to wait.
	for {
		if core.retired {
			core.mu.Unlock()
			return TreeStatus{}, pagedview.ErrExpired
		}
		if core.status.State != "" {
			break
		}
		if core.loading == nil {
			loading := make(chan struct{})
			core.loading = loading
			core.mu.Unlock()
			status, err := readStoreStatus(ctx, s)
			core.mu.Lock()
			core.loading = nil
			close(loading)
			if err != nil {
				core.mu.Unlock()
				return TreeStatus{}, err
			}
			if core.status.State == "" {
				core.status = status
			}
			continue
		}
		loading, instance := core.loading, core.instance
		core.mu.Unlock()
		if wait <= 0 {
			return TreeStatus{State: StateWarming, Instance: instance, Refreshing: true}, nil
		}
		workcount.Waited(ctx, workcount.WaitCatalogReadiness)
		select {
		case <-ctx.Done():
			return TreeStatus{}, ctx.Err()
		case <-loading:
		}
		core.mu.Lock()
	}
	epoch := core.captureEpochLocked()
	touch := func() {}
	if core.status.State == StateReady {
		touch = core.touchLocked(time.Now())
	}
	// A settled pass still running its tail picks up the request before it exits.
	if !core.publishingLocked() && core.status.State == StateReady && epoch != core.epoch && len(core.dirty) == 0 {
		core.full = true
	}
	// Incomplete watcher coverage requires periodic reconciliation.
	if !core.publishingLocked() && core.status.State == StateReady {
		coverage := repochange.Coverage(core.root.watchRoot())
		core.recordCoverageLocked(coverage, false)
		if coverage.Complete {
			core.coverageChecked = time.Now()
		} else {
			core.coverageChecked = time.Time{}
			validated := core.status.ValidatedAt
			if _, ok := s.(*indexStore); ok {
				validated = core.wholeWalk
			}
			if age := time.Since(validated); age < 0 || age > repochange.CoverageRevalidationInterval {
				core.full = true
			}
		}
	}
	if !core.building && (core.full || len(core.dirty) > 0) {
		core.startRefresh(ctx, s, broker, epoch)
	}
	done, readable, refreshing := core.done, core.readable, core.refreshingLocked()
	core.mu.Unlock()
	touch()
	if refreshing && wait > 0 && !closed(done) && !closed(readable) {
		workcount.Waited(ctx, workcount.WaitCatalogReadiness)
		timer := time.NewTimer(wait)
		defer timer.Stop()
		// A nil readable channel leaves only reconciliation completion and timeout active.
		select {
		case <-ctx.Done():
			return TreeStatus{}, ctx.Err()
		case <-done:
		case <-readable:
		case <-timer.C:
		}
	}
	core.mu.Lock()
	status := core.status
	status.Instance = core.instance
	status.Refreshing = core.refreshingLocked()
	core.mu.Unlock()
	return status, nil
}

func (s *storeCore) startRefresh(ctx context.Context, store projectionStore, broker *backgroundwork.Broker, epoch repochange.Epoch) {
	if s.retired {
		return
	}
	buildCtx, cancel := context.WithCancel(workcount.Detached(context.WithoutCancel(ctx)))
	s.cancel = cancel
	s.building = true
	s.settled = false
	s.done = make(chan struct{})
	if s.status.State != StateReady {
		if s.status.State != StateFailed {
			s.status.State = StateWarming
		}
		if store.partial() {
			s.readable = make(chan struct{})
		}
	}
	go refreshStore(buildCtx, store, broker, epoch)
}

// refreshStore runs reconciliation passes until the store agrees with the tree
// or the pass fails. Admission makes long discoveries yield their lane.
func refreshStore(ctx context.Context, s projectionStore, broker *backgroundwork.Broker, epoch repochange.Epoch) {
	core := s.core()
	core.mu.Lock()
	priority := backgroundwork.PriorityProactive
	if core.status.State != StateReady {
		priority = backgroundwork.PriorityInteractive
	}
	core.mu.Unlock()
	var err error
	index, indexed := s.(*indexStore)
	// Index discovery uses shared directory observations, which admit each I/O quantum.
	if !indexed {
		var release func()
		ctx, release, err = admitMetadata(ctx, broker, backgroundwork.Request{Key: s.workKey(), Epoch: epoch.Value, Lane: core.root.Path, Priority: priority, Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata}})
		if err == nil {
			defer release()
		}
	}
	for {
		if err == nil {
			if indexed {
				core.mu.Lock()
				start := core.coverageLocked()
				core.mu.Unlock()
				index.stores.notifyCoverage(start)
			}
			err = s.reconcile(ctx, epoch)
		}
		core.mu.Lock()
		if err == nil && ctx.Err() == nil && (core.full || len(core.dirty) > 0) {
			core.settled = false
			core.mu.Unlock()
			epoch = repochange.CurrentEpoch(core.root.Path)
			continue
		}
		failed := err != nil && ctx.Err() == nil
		if err != nil {
			core.full = true
			core.swept = repochange.Epoch{}
			core.status.Error = err.Error()
			if core.status.State != StateReady {
				core.status.State = StateFailed
			}
		}
		change := core.coverageLocked()
		core.releaseReadableLocked()
		if core.cancel != nil {
			core.cancel()
		}
		// Deliver failure coverage before clearing building/cancel and closing
		// done so WaitIndexIdle cannot observe idle ahead of the notification
		// and concurrent retirement/Drain always sees a callable core.cancel.
		if failed && indexed {
			core.mu.Unlock()
			index.stores.notifyCoverage(change)
			core.mu.Lock()
		}
		core.cancel = nil
		core.building = false
		close(core.done)
		core.mu.Unlock()
		return
	}
}

// peekBoardLocked reads the generation proof under the store lock.
// PeekIndexStatus first selects a live index for this whole-workspace root.
// Only its complete whole-tree walk can certify an unwatched generation.
func (s *storeCore) peekBoardLocked(root Root) (TreeStatus, bool) {
	status := s.status
	status.Instance = s.instance
	// The board supplies whole workspace roots. A subtree also needs an
	// independent parent generation proof, which this peek cannot supply.
	if root.watchRoot() != root.Path {
		return TreeStatus{}, false
	}
	if status.Error != "" || s.refreshingLocked() {
		status.Refreshing = s.refreshingLocked()
		return status, true
	}
	current, sampled := repochange.TryEpochSnapshot(s.epochProbe)
	coverage, known := repochange.TryCoverage(root.Path)
	if !known || !sampled {
		return TreeStatus{}, false
	}
	// Equality can rule out an old generation, but cannot certify a lost
	// watch. Unwatched roots rely on the last complete walk, never a prior
	// check of a now missing stream.
	now := time.Now()
	age := now.Sub(s.wholeWalk)
	recentWalk := !s.wholeWalk.IsZero() && age >= 0 && age <= repochange.CoverageRevalidationInterval
	if status.State != StateReady || status.Revision == 0 || !status.Complete || status.ValidatedAt.IsZero() {
		status.Refreshing = true
		return status, true
	}
	if !coverage.Watching {
		status.Refreshing = current != s.epoch || s.lastWatch.Watching || !recentWalk
		return status, true
	}
	checkedAge := now.Sub(s.coverageChecked)
	recentCheck := !s.coverageChecked.IsZero() && checkedAge >= 0 && checkedAge <= repochange.CoverageRevalidationInterval
	status.Refreshing = current != s.epoch || !coverage.Complete || !s.lastWatch.Complete || !s.lastWatch.SameContinuity(coverage) ||
		coverage.Opened.BootID == "" || coverage.Opened.Value == 0 || coverage.Opened != s.lastWatch.Opened ||
		(!recentWalk && !recentCheck)
	return status, true
}

// captureEpochLocked runs on opens, publication and watch dispatch. Path
// resolution belongs here, never in a foreground peek. Two physical roots
// can have the same numeric epoch. A rebind requires a full reconciliation
// even if it switches back before the next walk.
func (s *storeCore) captureEpochLocked() repochange.Epoch {
	epoch, probe := repochange.CaptureEpoch(s.root.Path)

	rebound := s.epochProbe != (repochange.EpochProbe{}) && s.epochProbe != probe

	// Background opens and pass settlement must resolve a busy sample.
	// A foreground peek instead declines without entering this path.
	coverage, known := repochange.TryCoverage(s.root.watchRoot())
	if !known {
		coverage = repochange.Coverage(s.root.watchRoot())
	}
	s.recordCoverageLocked(coverage, rebound)
	s.epochProbe = probe
	return epoch
}

// Direct readers do not necessarily open a tree projection. A busy
// registry cannot authorize reuse or displace the last confirmed watch.
func (s *storeCore) pollWatchLocked() bool {
	coverage, known := repochange.TryCoverage(s.root.watchRoot())
	if !known {
		// An unavailable initial sample is an unobserved interval. Never
		// certify a later registration as though it covered that interval.
		s.watchSampled = true
		return false
	}
	s.recordCoverageLocked(coverage, false)
	return true
}

func (s *storeCore) recordCoverageLocked(coverage repochange.WatchCoverage, rebound bool) {
	// Listing stores sample at admission. Summary stores start with the
	// first epoch probe. A new watch cannot cover an unwatched interval.
	if s.watchSampled && (coverage.Watching || s.lastWatch.Watching) {
		rebound = rebound || !s.lastWatch.SameContinuity(coverage) || (s.lastWatch.Complete && !coverage.Complete)
	}
	s.lastWatch, s.watchSampled = coverage, true
	if rebound {
		s.full = true
		s.dirty = nil
		s.observed, s.swept = repochange.Epoch{}, repochange.Epoch{}
		s.coverageChecked, s.wholeWalk = time.Time{}, time.Time{}
		if s.invalidateListingsOnGap != nil {
			s.invalidateListingsOnGap()
		}
	}
}

// settleEpoch records the epoch a completed pass observed, and asks for another
// pass when a write overtook it.
func (s *storeCore) settleEpoch(epoch repochange.Epoch) {
	s.epoch = epoch
	current := s.captureEpochLocked()
	if current == epoch || len(s.dirty) > 0 {
		return
	}
	if current == s.observed {
		s.epoch = s.observed
		return
	}
	s.full = true
}

// sweptThrough reports whether a whole-tree pass of rootPath began at or after
// the change accepted at through.
func (s *storeCore) sweptThrough(rootPath string, through repochange.Epoch) bool {
	if through.Value == 0 || through.BootID != s.swept.BootID || through.Value > s.swept.Value {
		return false
	}
	return canonicalCatalogDir(rootPath) == canonicalCatalogDir(s.root.Path)
}

// invalidateTrees records changes accepted at through; zero means unknown.
func (c *TreeStores) invalidateTrees(rootPath string, paths []string, through repochange.Epoch) {
	if c == nil {
		return
	}
	c.invalidateDeclarations(rootPath, paths)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.trees {
		core := s.core()
		changed, relevant := treeChangesForRoot(rootPath, core.root.Path, paths)
		if !relevant {
			continue
		}
		if index, ok := s.(*indexStore); ok {
			policy := index.walkPolicy()
			filtered := changed[:0]
			for _, rel := range changed {
				if policy.boundaryPath(rel, false) == "" {
					filtered = append(filtered, rel)
				}
			}
			if len(changed) > 0 && len(filtered) == 0 {
				continue
			}
			changed = filtered
		}
		core.mu.Lock()
		core.observed = core.captureEpochLocked()
		swept := len(changed) == 0 && core.sweptThrough(rootPath, through)
		if index, ok := s.(*indexStore); ok && !swept {
			index.invalidateObservationsLocked(changed)
		}
		changed, relevant = s.scopeChanges(changed)
		if !relevant || swept {
			if !core.publishingLocked() && !core.full && len(core.dirty) == 0 {
				core.epoch = core.observed
			}
			core.mu.Unlock()
			continue
		}
		core.recordChanges(changed)
		if !core.building && core.status.State != "" {
			core.startRefresh(context.Background(), s, c.broker, repochange.CurrentEpoch(core.root.Path))
		}
		core.mu.Unlock()
	}
}

func (c *TreeStores) observeTreeEpoch(rootPath string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.trees {
		core := s.core()
		_, relevant := treeChangesForRoot(rootPath, core.root.Path, []string{"."})
		if !relevant {
			continue
		}
		core.mu.Lock()
		core.observed = core.captureEpochLocked()
		if !core.publishingLocked() && !core.full && len(core.dirty) == 0 {
			core.epoch = core.observed
		}
		core.mu.Unlock()
	}
}

// Drain cancels catalog discovery, checkpoints, and content indexing and joins
// their workers. Existing generation pins remain readable until released.

func treeChangesForRoot(eventRoot, indexRoot string, paths []string) ([]string, bool) {
	if out, ok := treeChangesBetweenCleaned(cleanAbs(eventRoot), cleanAbs(indexRoot), paths); ok {
		return out, true
	}
	evCanon, idxCanon := canonicalCatalogDir(eventRoot), canonicalCatalogDir(indexRoot)
	if evCanon == "" || idxCanon == "" {
		return nil, false
	}
	return treeChangesBetweenCleaned(evCanon, idxCanon, paths)
}

func canonicalCatalogDir(value string) string {
	cleaned := cleanAbs(value)
	if cleaned == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func treeChangesBetweenCleaned(eventRoot, indexRoot string, paths []string) ([]string, bool) {
	if eventRoot == "" || indexRoot == "" {
		return nil, false
	}
	if eventRoot == indexRoot {
		return paths, true
	}
	base, err := filepath.Rel(eventRoot, indexRoot)
	if err != nil || base == ".." || hasParentPrefix(base) {
		sub, subErr := filepath.Rel(indexRoot, eventRoot)
		if subErr != nil || sub == "." || sub == ".." || hasParentPrefix(sub) {
			return nil, false
		}
		if len(paths) == 0 {
			return []string{filepath.ToSlash(sub)}, true
		}
		var mapped []string
		for _, p := range paths {
			rel := p
			if filepath.IsAbs(rel) {
				var relErr error
				rel, relErr = filepath.Rel(eventRoot, rel)
				if relErr != nil {
					continue
				}
			}
			rel = filepath.Clean(filepath.FromSlash(rel))
			if rel == ".." || hasParentPrefix(rel) {
				continue
			}
			if rel == "." {
				mapped = append(mapped, filepath.ToSlash(sub))
			} else {
				mapped = append(mapped, filepath.ToSlash(filepath.Join(sub, rel)))
			}
		}
		return mapped, len(mapped) > 0
	}
	if len(paths) == 0 {
		return nil, true
	}
	var out []string
	for _, p := range paths {
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(eventRoot, filepath.FromSlash(p))
		}
		rel, e := filepath.Rel(indexRoot, abs)
		if e != nil {
			continue
		}
		if rel == "." || rel == ".." || hasParentPrefix(rel) {
			ancestor, e := filepath.Rel(abs, indexRoot)
			if e == nil && ancestor != ".." && !hasParentPrefix(ancestor) {
				return nil, true
			}
			continue
		}
		out = append(out, filepath.ToSlash(rel))
	}
	return out, len(out) > 0
}

// hasParentPrefix reports whether a relative path climbs out of its base.
func hasParentPrefix(rel string) bool {
	return strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// closed reports whether ch is closed; a nil channel never is.
func closed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}
