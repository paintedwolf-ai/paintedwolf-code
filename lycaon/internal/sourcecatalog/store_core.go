package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	catalogdb "github.com/lycaon/lycaon/internal/db"
	"net/url"
	"os"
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
	// places points to TreeStores.places, the single owner of resolved physical directories.
	places    *rootPlaces
	place     placeStamp
	passPlace placeStamp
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
	readable chan struct{}
	dirty    map[string]struct{}
	full     bool
	epoch    repochange.Epoch
	// observed is the newest epoch whose changes were all delivered and recorded.
	observed repochange.Epoch
	// told means a reader heard that a change is on its way and is owed a notice.
	told bool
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
	if s.passPlace.valid() {
		s.place = s.passPlace
	}
	s.setStatusLocked(status)
	s.settleEpoch(epoch)
	if s.places != nil && (!s.place.valid() || s.place != s.places.rootStamp(s.root)) {
		s.full = true
	}
	s.settled = true
}

// refreshingLocked reports whether a generation newer than the published one
// is pending: a requested pass, or a running pass that has not published its last.
func (s *storeCore) refreshingLocked() bool {
	return s.full || len(s.dirty) > 0 || s.publishingLocked()
}

func (s *storeCore) rootKey() repochange.PhysicalKey {
	return s.places.physicalKey(s.root.Path)
}

func (s *storeCore) watchKey() repochange.PhysicalKey {
	return s.places.watchPhysicalKey(s.root)
}

func (s *storeCore) watchRegKey() repochange.WatchKey {
	return s.places.watchRegistrationKey(s.root)
}

func (s *storeCore) watchComplete() bool {
	return repochange.CoverageByKey(s.watchRegKey()).CompleteFor(s.watchKey())
}

// awaitingLocked reports whether a change that may touch the store is on its
// way and not yet in it: a whole-tree pass begun since has read it from the
// disk. The caller tells a reader, who is then owed the end of the delivery.
func (s *storeCore) awaitingLocked() bool {
	if !repochange.DeliveringByKey(s.watchKey(), s.rootKey()) {
		return false
	}
	// A subtree's own epoch does not count changes reported at the watched root.
	if !s.root.Scoped() && s.sweptThrough(string(s.rootKey()), repochange.CurrentEpochByKey(s.rootKey())) {
		return false
	}
	s.told = true
	return true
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
	currentPlace := s.places.rootStamp(s.root)
	full := s.full || (s.places != nil && (!currentPlace.valid() || s.place != currentPlace))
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
func openStore(ctx context.Context, s projectionStore, wait time.Duration, trees *TreeStores) (TreeStatus, error) {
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
	if wait > 0 && core.status.State == StateReady {
		var err error
		if wait, err = core.awaitDelivery(ctx, wait); err != nil {
			return TreeStatus{}, err
		}
	}
	epoch := repochange.CurrentEpochByKey(core.rootKey())
	touch := func() {}
	if core.status.State == StateReady {
		touch = core.touchLocked(time.Now())
	}
	// A settled pass still running its tail picks up the request before it exits.
	// While a change is on its way its paths are not known here yet; its delivery
	// brings them, so the whole tree is not read for it.
	if !core.publishingLocked() && core.status.State == StateReady && (!repochange.EpochCurrentByKey(core.rootKey(), core.epoch) || (core.places != nil && (!core.place.valid() || core.place != core.places.rootStamp(core.root)))) && len(core.dirty) == 0 && !core.awaitingLocked() {
		core.full = true
	}
	// Incomplete watcher coverage requires periodic reconciliation.
	if !core.publishingLocked() && core.status.State == StateReady && !core.watchComplete() &&
		time.Since(core.status.ValidatedAt) > repochange.CoverageRevalidationInterval {
		core.full = true
	}
	if !core.building && (core.full || len(core.dirty) > 0) {
		core.startRefresh(ctx, s, trees, epoch)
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
	status := core.coverageLocked().Status
	core.mu.Unlock()
	return status, nil
}

// awaitDelivery gives a change on its way up to wait to arrive, so the caller
// joins the pass it starts, and returns the rest of wait. It is called and
// returns with the store locked, except with an error.
func (s *storeCore) awaitDelivery(ctx context.Context, wait time.Duration) (time.Duration, error) {
	deadline := time.Now().Add(wait)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		delivered := repochange.DeliveryByKey(s.watchKey(), s.rootKey())
		if delivered == nil || !s.awaitingLocked() {
			return max(time.Until(deadline), 0), nil
		}
		s.mu.Unlock()
		workcount.Waited(ctx, workcount.WaitCatalogReadiness)
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-delivered:
		case <-timer.C:
			s.mu.Lock()
			return 0, nil
		}
		s.mu.Lock()
		if s.retired {
			s.mu.Unlock()
			return 0, pagedview.ErrExpired
		}
	}
}

func (s *storeCore) startRefresh(ctx context.Context, store projectionStore, trees *TreeStores, epoch repochange.Epoch) {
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
	go refreshStore(buildCtx, store, trees, epoch)
}

// refreshStore runs reconciliation passes until the store agrees with the tree
// or the pass fails. Admission makes long discoveries yield their lane.
func refreshStore(ctx context.Context, s projectionStore, trees *TreeStores, epoch repochange.Epoch) {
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
		ctx, release, err = admitMetadata(ctx, trees.broker, backgroundwork.Request{
			Key: s.workKey(), Epoch: epoch.Value, Lane: core.root.Path, Priority: priority,
			Resources: []backgroundwork.Resource{backgroundwork.ResourceMetadata},
		}, trees.volumesBelow(core.root.Path), core.root.Path)
		if err == nil {
			defer release()
		}
	}
	for {
		if err == nil {
			core.mu.Lock()
			needPhys := core.full || trees.places.known(core.root.Path) == "" || trees.places.known(core.root.watchRoot()) == ""
			core.mu.Unlock()
			if needPhys {
				_, _ = trees.resolveAndNotePhysicalDir(core.root.Path)
				if watchRoot := core.root.watchRoot(); watchRoot != core.root.Path {
					_, _ = trees.resolveAndNotePhysicalDir(watchRoot)
				}
			}
			if indexed {
				core.mu.Lock()
				start := core.coverageLocked()
				core.mu.Unlock()
				index.stores.notifyCoverage(start)
			}
			place := trees.places.rootStamp(core.root)
			var detached *os.Root
			core.mu.Lock()
			core.passPlace = place
			if !core.place.valid() || core.place != place {
				core.full = true
				if indexed {
					index.invalidateObservationsLocked(nil)
					index.invalidateContentLocked()
					detached = index.navigation.Detach()
				}
			}
			core.mu.Unlock()
			if detached != nil {
				_ = detached.Close()
			}
			err = s.reconcile(ctx, epoch)
			if err == nil {
				core.mu.Lock()
				core.place = place
				if !place.valid() || place != trees.places.rootStamp(core.root) {
					core.full = true
				}
				core.mu.Unlock()
			}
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
		core.building = false
		change := core.coverageLocked()
		core.releaseReadableLocked()
		if core.cancel != nil {
			core.cancel()
			core.cancel = nil
		}
		close(core.done)
		core.mu.Unlock()
		// A canceled pass is drained or suspended, not failed.
		if failed && indexed {
			index.stores.notifyCoverage(change)
		}
		return
	}
}

// settleEpoch records the epoch a completed pass observed, and asks for another
// pass when a write overtook it.
func (s *storeCore) settleEpoch(epoch repochange.Epoch) {
	s.epoch = epoch
	if repochange.EpochCurrentByKey(s.rootKey(), epoch) || len(s.dirty) > 0 {
		return
	}
	if repochange.EpochCurrentByKey(s.rootKey(), s.observed) {
		s.epoch = s.observed
		return
	}
	if repochange.DeliveringByKey(s.watchKey(), s.rootKey()) {
		// The end of the delivery adopts the epoch or brings the change.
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
	evClean := cleanAbs(rootPath)
	return evClean == string(s.rootKey()) || evClean == cleanAbs(s.root.Path)
}

// onTreePlaceMoved invalidates every tree and declaration store for rootPath
// when its resolved physical directory changes, requesting a full pass against
// the new location. Detached os.Root handles are closed after TreeStores.mu is
// released so no filesystem I/O executes under TreeStores.mu.
func (c *TreeStores) onTreePlaceMoved(rootPath string, _, _ PhysicalDir) {
	if c == nil || rootPath == "" {
		return
	}
	var detachedRoots []*os.Root
	c.mu.Lock()
	for _, s := range c.trees {
		core := s.core()
		if cleanAbs(core.root.Path) != rootPath && cleanAbs(core.root.watchRoot()) != rootPath {
			continue
		}
		core.mu.Lock()
		core.recordChanges(nil)
		core.epoch = repochange.Epoch{}
		core.observed = repochange.Epoch{}
		core.swept = repochange.Epoch{}
		if index, ok := s.(*indexStore); ok {
			index.invalidateObservationsLocked(nil)
			index.invalidateContentLocked()
			if detached := index.navigation.Detach(); detached != nil {
				detachedRoots = append(detachedRoots, detached)
			}
		}
		core.mu.Unlock()
	}
	c.mu.Unlock()
	for _, root := range detachedRoots {
		_ = root.Close()
	}
	c.invalidateDeclarationsByRoot(rootPath)
}

// invalidateTrees records changes accepted at through; zero means unknown.
// Under TreeStores.mu and core.mu it performs in-memory selection and recording
// only; filesystem checks (boundaries, symlink resolution) happen in the
// store's own background pass outside locks.
func (c *TreeStores) invalidateTrees(rootPath string, paths []string, through repochange.Epoch) {
	if c == nil {
		return
	}
	c.invalidateDeclarations(rootPath, paths)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.trees {
		core := s.core()
		core.mu.Lock()
		changed, relevant := treeChangesForKnownPlaces(rootPath, core.root.Path, c.places.known(core.root.Path), paths)
		if !relevant {
			core.mu.Unlock()
			continue
		}
		if _, ok := s.(*indexStore); ok && len(changed) > 0 {
			filtered := changed[:0]
			for _, rel := range changed {
				if !skippedIndexPath(rel) {
					filtered = append(filtered, rel)
				}
			}
			if len(filtered) == 0 {
				core.mu.Unlock()
				continue
			}
			changed = filtered
		}
		swept := len(changed) == 0 && core.sweptThrough(rootPath, through)
		if index, ok := s.(*indexStore); ok && !swept {
			index.invalidateObservationsLocked(changed)
		}
		changed, relevant = s.scopeChanges(changed)
		if !relevant || swept {
			core.mu.Unlock()
			continue
		}
		core.recordChanges(changed)
		if !core.building && core.status.State != "" {
			core.startRefresh(context.Background(), s, c, repochange.CurrentEpochByKey(core.rootKey()))
		}
		core.mu.Unlock()
	}
}

func (c *TreeStores) adoptTreeEpoch(rootPath string) {
	if c == nil {
		return
	}
	var settled []CoverageChange
	c.mu.Lock()
	for _, s := range c.trees {
		core := s.core()
		core.mu.Lock()
		if _, relevant := treeChangesForKnownPlaces(rootPath, core.root.Path, c.places.known(core.root.Path), []string{"."}); !relevant {
			core.mu.Unlock()
			continue
		}
		if core.adoptEpochLocked() {
			if _, indexed := s.(*indexStore); indexed {
				settled = append(settled, core.coverageLocked())
			}
		}
		core.mu.Unlock()
	}
	c.mu.Unlock()
	for _, change := range settled {
		c.notifyCoverage(change)
	}
}

// adoptEpochLocked takes over the current epoch once nothing that may touch the
// store is on its way, and reports whether a reader is owed the notice.
func (s *storeCore) adoptEpochLocked() bool {
	// Read before the question: what is accepted later belongs to a later epoch.
	epoch := repochange.CurrentEpochByKey(s.rootKey())
	if repochange.DeliveringByKey(s.watchKey(), s.rootKey()) {
		return false
	}
	s.observed = epoch
	if !s.publishingLocked() && !s.full && len(s.dirty) == 0 {
		s.epoch = epoch
	}
	told := s.told
	s.told = false
	return told
}

// Drain cancels catalog discovery, checkpoints, and content indexing and joins
// their workers. Existing generation pins remain readable until released.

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
