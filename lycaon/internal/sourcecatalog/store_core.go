package sourcecatalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	catalogdb "github.com/lycaon/lycaon/internal/db"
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

// storeCore holds an index's storage, one background reconciliation, and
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
	readable chan struct{}
	dirty    map[string]struct{}
	full     bool
	epoch    repochange.Epoch
	observed repochange.Epoch
	// swept is the epoch a whole-tree pass began at. That pass, running or
	// published, reflects every change accepted by then.
	swept    repochange.Epoch
	lastUsed time.Time
	// touched records the last retention timestamp written to the file.
	touched time.Time
	// policy is the initial walk policy and is immutable once the store opens.
	policy walkPolicy
}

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

// readStoreStatus reads a store's published generation from its file. A store
// without one remains warming.
func readStoreStatus(ctx context.Context, s *indexStore) (TreeStatus, error) {
	db, err := openTreeDB(ctx, s.file)
	if err != nil {
		return TreeStatus{}, err
	}
	defer func() { _ = db.Close() }()
	if _, err = db.ExecContext(ctx, indexSchema); err != nil {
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

// openStore refreshes an index and reports whether a generation is readable.
// Wait limits the caller's wait without canceling the shared build.
func openStore(ctx context.Context, s *indexStore, wait time.Duration) (TreeStatus, error) {
	workcount.LockCounted(ctx, &s.mu)
	// The first opener reads the store's file with the store unlocked; others
	// see it warming, or wait for the read when they asked to wait.
	for {
		if s.retired {
			s.mu.Unlock()
			return TreeStatus{}, pagedview.ErrExpired
		}
		if s.status.State != "" {
			break
		}
		if s.loading == nil {
			loading := make(chan struct{})
			s.loading = loading
			s.mu.Unlock()
			status, err := readStoreStatus(ctx, s)
			s.mu.Lock()
			s.loading = nil
			close(loading)
			if err != nil {
				s.mu.Unlock()
				return TreeStatus{}, err
			}
			if s.status.State == "" {
				s.status = status
			}
			continue
		}
		loading, instance := s.loading, s.instance
		s.mu.Unlock()
		if wait <= 0 {
			return TreeStatus{State: StateWarming, Instance: instance, Refreshing: true}, nil
		}
		workcount.Waited(ctx, workcount.WaitCatalogReadiness)
		select {
		case <-ctx.Done():
			return TreeStatus{}, ctx.Err()
		case <-loading:
		}
		s.mu.Lock()
	}
	epoch := repochange.CurrentEpoch(s.root.Path)
	touch := func() {}
	if s.status.State == StateReady {
		touch = s.touchLocked(time.Now())
	}
	// A settled pass still running its tail picks up the request before it exits.
	if !s.publishingLocked() && s.status.State == StateReady && !repochange.EpochCurrent(s.root.Path, s.epoch) && len(s.dirty) == 0 {
		s.full = true
	}
	// Incomplete watcher coverage requires periodic reconciliation.
	if !s.publishingLocked() && s.status.State == StateReady && !repochange.Coverage(s.root.watchRoot()).Complete &&
		time.Since(s.status.ValidatedAt) > repochange.CoverageRevalidationInterval {
		s.full = true
	}
	if !s.building && (s.full || len(s.dirty) > 0) {
		s.startRefresh(ctx, epoch)
	}
	done, readable, refreshing := s.done, s.readable, s.refreshingLocked()
	s.mu.Unlock()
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
	s.mu.Lock()
	status := s.status
	status.Instance = s.instance
	status.Refreshing = s.refreshingLocked()
	s.mu.Unlock()
	return status, nil
}

func (s *indexStore) startRefresh(ctx context.Context, epoch repochange.Epoch) {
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
		s.readable = make(chan struct{})
	}
	go s.refresh(buildCtx, epoch)
}

// refresh runs reconciliation passes until the index agrees with the tree or a
// pass fails. Shared directory observations admit each I/O quantum.
func (s *indexStore) refresh(ctx context.Context, epoch repochange.Epoch) {
	for {
		s.mu.Lock()
		start := s.coverageLocked()
		s.mu.Unlock()
		s.stores.notifyCoverage(start)
		err := s.reconcile(ctx, epoch)
		s.mu.Lock()
		if err == nil && ctx.Err() == nil && (s.full || len(s.dirty) > 0) {
			s.settled = false
			s.mu.Unlock()
			epoch = repochange.CurrentEpoch(s.root.Path)
			continue
		}
		failed := err != nil && ctx.Err() == nil
		if err != nil {
			s.full = true
			s.swept = repochange.Epoch{}
			s.status.Error = err.Error()
			if s.status.State != StateReady {
				s.status.State = StateFailed
			}
		}
		s.building = false
		change := s.coverageLocked()
		s.releaseReadableLocked()
		if s.cancel != nil {
			s.cancel()
			s.cancel = nil
		}
		close(s.done)
		s.mu.Unlock()
		// A canceled pass is drained or suspended, not failed.
		if failed {
			s.stores.notifyCoverage(change)
		}
		return
	}
}

// settleEpoch records the epoch a completed pass observed, and asks for another
// pass when a write overtook it.
func (s *storeCore) settleEpoch(epoch repochange.Epoch) {
	s.epoch = epoch
	if repochange.EpochCurrent(s.root.Path, epoch) || len(s.dirty) > 0 {
		return
	}
	if repochange.EpochCurrent(s.root.Path, s.observed) {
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
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.trees {
		changed, relevant := treeChangesForRoot(rootPath, s.root.Path, paths)
		if !relevant {
			continue
		}
		policy := s.walkPolicy()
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
		s.mu.Lock()
		s.observed = repochange.CurrentEpoch(s.root.Path)
		swept := len(changed) == 0 && s.sweptThrough(rootPath, through)
		if !swept {
			s.invalidateObservationsLocked(changed)
		}
		changed, relevant = s.scopeChanges(changed)
		if !relevant || swept {
			if !s.publishingLocked() && !s.full && len(s.dirty) == 0 {
				s.epoch = s.observed
			}
			s.mu.Unlock()
			continue
		}
		s.recordChanges(changed)
		if !s.building && s.status.State != "" {
			s.startRefresh(context.Background(), repochange.CurrentEpoch(s.root.Path))
		}
		s.mu.Unlock()
	}
}

func (c *TreeStores) observeTreeEpoch(rootPath string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.trees {
		_, relevant := treeChangesForRoot(rootPath, s.root.Path, []string{"."})
		if !relevant {
			continue
		}
		s.mu.Lock()
		s.observed = repochange.CurrentEpoch(s.root.Path)
		if !s.publishingLocked() && !s.full && len(s.dirty) == 0 {
			s.epoch = s.observed
		}
		s.mu.Unlock()
	}
}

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

// truncateTreeWAL checkpoints committed pages; pinned readers defer truncation.
// A truncating checkpoint holds the writer lock while it waits for readers, so
// it runs on its own connection that never waits: a reader pinned to an earlier
// generation leaves the log for a later pass instead of stalling every writer
// for the busy timeout.
func truncateTreeWAL(ctx context.Context, file string) {
	db, err := openTreeDBWaiting(ctx, file, 0)
	if err != nil {
		slog.DebugContext(ctx, "catalog wal checkpoint failed", "file", file, "err", err)
		return
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	if err != nil {
		slog.DebugContext(ctx, "catalog wal checkpoint failed", "file", file, "err", err)
		return
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var busy, logFrames, checkpointed int
		if err := rows.Scan(&busy, &logFrames, &checkpointed); err != nil {
			return
		}
		if busy != 0 {
			slog.DebugContext(ctx, "catalog wal checkpoint left frames pinned", "file", file,
				"log_frames", logFrames, "checkpointed_frames", checkpointed)
		}
	}
	if err := rows.Err(); err != nil {
		slog.DebugContext(ctx, "catalog wal checkpoint failed", "file", file, "err", err)
	}
}
