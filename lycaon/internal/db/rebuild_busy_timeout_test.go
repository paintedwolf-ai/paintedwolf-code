package db

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

func enableDirtyWAL(t *testing.T, source string) {
	t.Helper()
	writer, err := openCounted(fileDSN(source, writerDSNQuery), nil)
	testutil.FailErr(t, "open legacy WAL writer", err)
	defer func() { _ = writer.Close() }()
	var mode string
	testutil.FailErr(t, "enable WAL mode", writer.QueryRowContext(t.Context(), `PRAGMA journal_mode=WAL`).Scan(&mode))
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	_, err = writer.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint=0`)
	testutil.FailErr(t, "disable autocheckpoint", err)
	_, err = writer.ExecContext(t.Context(), `INSERT OR REPLACE INTO store_meta(key, value) VALUES('d244_wal_probe', '1')`)
	testutil.FailErr(t, "write uncheckpointed WAL frame", err)
}

func seedDirtyWALLegacyStore(t *testing.T) string {
	t.Helper()
	source, _ := seedLegacyManifestStore(t, t.TempDir(), map[string]int{"/work/a": 3})
	enableDirtyWAL(t, source)
	return source
}

func holdWriteLockUntil(t *testing.T, dbPath string, release <-chan struct{}) (started <-chan struct{}, done <-chan error) {
	t.Helper()
	ready := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		conn, err := openCounted(fileDSN(dbPath, writerDSNQuery), nil)
		if err != nil {
			close(ready)
			finished <- err
			return
		}
		tx, err := conn.BeginTx(context.Background(), nil)
		if err != nil {
			_ = conn.Close()
			close(ready)
			finished <- err
			return
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO store_meta(key, value) VALUES('d244_writer_hold', '1')`); err != nil {
			_ = tx.Rollback()
			_ = conn.Close()
			close(ready)
			finished <- err
			return
		}
		close(ready)
		<-release
		if err := tx.Commit(); err != nil {
			_ = conn.Close()
			finished <- err
			return
		}
		finished <- conn.Close()
	}()
	return ready, finished
}

func holdReadLockUntil(t *testing.T, dbPath string, release <-chan struct{}) (started <-chan struct{}, done <-chan error) {
	t.Helper()
	ready := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		conn, err := openCounted(fileDSN(dbPath, readerDSNQuery), nil)
		if err != nil {
			close(ready)
			finished <- err
			return
		}
		tx, err := conn.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			_ = conn.Close()
			close(ready)
			finished <- err
			return
		}
		var one int
		if err := tx.QueryRow(`SELECT 1 FROM store_meta LIMIT 1`).Scan(&one); err != nil {
			_ = tx.Rollback()
			_ = conn.Close()
			close(ready)
			finished <- err
			return
		}
		close(ready)
		<-release
		_ = tx.Rollback()
		finished <- conn.Close()
	}()
	return ready, finished
}

func holdTransientReadLock(t *testing.T, dbPath string, hold time.Duration) (started <-chan struct{}, done <-chan error) {
	t.Helper()
	release := make(chan struct{})
	ready, finished := holdReadLockUntil(t, dbPath, release)
	go func() {
		<-ready
		timer := time.NewTimer(hold)
		defer timer.Stop()
		<-timer.C
		close(release)
	}()
	return ready, finished
}

func TestSealRebuiltStoreWaitsForTransientReaderLock(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	ready, done := holdTransientReadLock(t, source, 150*time.Millisecond)
	<-ready

	if err := sealRebuiltStore(t.Context(), source); err != nil {
		t.Fatalf("sealRebuiltStore failed under transient reader lock: %v", err)
	}
	testutil.FailErr(t, "release transient reader", <-done)

	// Confirm the sealed store is in DELETE mode with no active WAL sidecar.
	reader, err := OpenReadOnly(t.Context(), source)
	testutil.FailErr(t, "open sealed store", err)
	defer func() { _ = reader.Close() }()
	var mode string
	testutil.FailErr(t, "read sealed journal_mode", reader.QueryRowContext(t.Context(), `PRAGMA journal_mode`).Scan(&mode))
	if mode != "delete" {
		t.Fatalf("sealed journal_mode = %q, want delete", mode)
	}
}

func TestCheckpointRebuildSourceWaitsForTransientWriterLock(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	release := make(chan struct{})
	ready, done := holdWriteLockUntil(t, source, release)
	go func() {
		<-ready
		timer := time.NewTimer(150 * time.Millisecond)
		defer timer.Stop()
		<-timer.C
		close(release)
	}()
	<-ready

	if err := checkpointRebuildSource(t.Context(), source); err != nil {
		t.Fatalf("checkpointRebuildSource failed under transient writer lock: %v", err)
	}
	testutil.FailErr(t, "release transient writer", <-done)
}

func TestUpgradeRetainedWaitsForTransientSourceLock(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	ready, done := holdTransientReadLock(t, source, 150*time.Millisecond)
	<-ready

	store, err := OpenWithOptions(
		t.Context(),
		source,
		UpgradeHooks{Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil }},
		StoreOptions{FastTestSync: true},
	)
	if err != nil {
		t.Fatalf("OpenWithOptions failed upgrading WAL store under transient lock: %v", err)
	}
	defer func() { _ = store.Close() }()
	testutil.FailErr(t, "release transient reader", <-done)

	var rev int
	testutil.FailErr(t, "read upgraded user_version", store.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&rev))
	if rev != SchemaVersion {
		t.Fatalf("upgraded schema version = %d, want %d (dir=%s)", rev, SchemaVersion, filepath.Dir(source))
	}
}

func TestUpgradeReleased102StoreWaitsForTransientWALLock(t *testing.T) {
	source := copyReleasedStore(t, "1.0.2")
	enableDirtyWAL(t, source)
	ready, done := holdTransientReadLock(t, source, 150*time.Millisecond)
	<-ready

	store, err := OpenWithOptions(
		t.Context(),
		source,
		UpgradeHooks{Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil }},
		StoreOptions{FastTestSync: true},
	)
	testutil.FailErr(t, "upgrade 1.0.2 WAL store under transient lock", err)
	defer func() { _ = store.Close() }()
	testutil.FailErr(t, "release transient reader", <-done)

	var integrity string
	testutil.FailErr(t, "integrity_check upgraded 1.0.2 store", store.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity))
	if integrity != "ok" {
		t.Fatalf("upgraded 1.0.2 integrity_check = %q, want ok", integrity)
	}
	var rev int
	testutil.FailErr(t, "read upgraded 1.0.2 user_version", store.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&rev))
	if rev != SchemaVersion {
		t.Fatalf("upgraded 1.0.2 schema version = %d, want %d", rev, SchemaVersion)
	}
	var probe string
	testutil.FailErr(t, "read preserved 1.0.2 WAL probe row", store.QueryRowContext(t.Context(), `SELECT value FROM store_meta WHERE key = 'd244_wal_probe'`).Scan(&probe))
	if probe != "1" {
		t.Fatalf("upgraded 1.0.2 WAL probe = %q, want 1", probe)
	}
}

func assertLegacyStoreUsableAndUpgradable(t *testing.T, source string) {
	t.Helper()
	if _, statErr := os.Stat(rebuildMarker(source)); !os.IsNotExist(statErr) {
		t.Fatalf("failed rebuild left journal marker: %v", statErr)
	}
	workDirs, globErr := filepath.Glob(filepath.Join(filepath.Dir(source), StoreUpgradeDirectoryPrefix+"*"))
	testutil.FailErr(t, "check leftover rebuild work dirs", globErr)
	if len(workDirs) != 0 {
		t.Fatalf("failed rebuild left work directories: %v", workDirs)
	}

	reader, err := OpenReadOnly(t.Context(), source)
	testutil.FailErr(t, "reopen original store read-only", err)
	var integrity string
	testutil.FailErr(t, "integrity_check original store", reader.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity))
	if integrity != "ok" {
		_ = reader.Close()
		t.Fatalf("original store integrity_check = %q, want ok", integrity)
	}
	var rev int
	testutil.FailErr(t, "read original user_version", reader.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&rev))
	if rev != 4 {
		_ = reader.Close()
		t.Fatalf("original store user_version = %d, want 4", rev)
	}
	var probe string
	testutil.FailErr(t, "read original WAL probe row", reader.QueryRowContext(t.Context(), `SELECT value FROM store_meta WHERE key = 'd244_wal_probe'`).Scan(&probe))
	if probe != "1" {
		_ = reader.Close()
		t.Fatalf("original store WAL probe = %q, want 1", probe)
	}
	testutil.FailErr(t, "close original read-only handle", reader.Close())

	recovered, err := OpenWithOptions(
		t.Context(),
		source,
		UpgradeHooks{Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil }},
		StoreOptions{FastTestSync: true},
	)
	testutil.FailErr(t, "recover and upgrade original store after lock clears", err)
	defer func() { _ = recovered.Close() }()

	testutil.FailErr(t, "integrity_check upgraded store", recovered.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity))
	if integrity != "ok" {
		t.Fatalf("upgraded store integrity_check = %q, want ok", integrity)
	}
	testutil.FailErr(t, "read upgraded user_version", recovered.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&rev))
	if rev != SchemaVersion {
		t.Fatalf("upgraded schema version = %d, want %d", rev, SchemaVersion)
	}
	testutil.FailErr(t, "read preserved WAL probe row", recovered.QueryRowContext(t.Context(), `SELECT value FROM store_meta WHERE key = 'd244_wal_probe'`).Scan(&probe))
	if probe != "1" {
		t.Fatalf("upgraded store WAL probe = %q, want 1", probe)
	}
}

type sqliteBusyCancelContext struct {
	context.Context
	cancel       context.CancelFunc
	once         sync.Once
	observedBusy atomic.Bool
}

func (c *sqliteBusyCancelContext) Done() <-chan struct{} {
	if !c.observedBusy.Load() && inSQLiteBusyHandler() {
		c.once.Do(func() {
			c.observedBusy.Store(true)
			c.cancel()
		})
	}
	return c.Context.Done()
}

func inSQLiteBusyHandler() bool {
	var pcs [16]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".busyHandler") && strings.Contains(frame.Function, "modernc.org/sqlite") {
			return true
		}
		if !more {
			return false
		}
	}
}

func TestSealRebuiltStoreHonorsContextCancelWhileBusy(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	release := make(chan struct{})
	ready, done := holdReadLockUntil(t, source, release)
	<-ready

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var busyWaits atomic.Int32
	baseNow := time.Unix(0, 0)
	prevNow := sealBusyNow
	prevWait := sealBusyWait
	sealBusyNow = func() time.Time { return baseNow }
	sealBusyWait = func(waitCtx context.Context, delay time.Duration) error {
		busyWaits.Add(1)
		cancel()
		return prevWait(waitCtx, delay)
	}
	t.Cleanup(func() {
		sealBusyNow = prevNow
		sealBusyWait = prevWait
	})

	err := sealRebuiltStore(ctx, source)
	close(release)
	if got := busyWaits.Load(); got != 1 {
		t.Fatalf("sealRebuiltStore busy waits = %d, want 1 before cancellation", got)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sealRebuiltStore under cancelled context = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrStoreIncompatible) {
		t.Fatalf("cancelled sealRebuiltStore misclassified as store incompatibility: %v", err)
	}
	testutil.FailErr(t, "release transient reader", <-done)
	assertLegacyStoreUsableAndUpgradable(t, source)
}

func TestCheckpointRebuildSourceHonorsContextCancelWhileBusy(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	release := make(chan struct{})
	ready, done := holdWriteLockUntil(t, source, release)
	<-ready

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var enteredCheckpoint atomic.Bool
	var busyCtx *sqliteBusyCancelContext
	prevHook := checkpointRebuildContextHook
	checkpointRebuildContextHook = func(hookCtx context.Context, path string) context.Context {
		if filepath.Clean(path) != filepath.Clean(source) {
			return hookCtx
		}
		enteredCheckpoint.Store(true)
		busyCtx = &sqliteBusyCancelContext{
			Context: hookCtx,
			cancel:  cancel,
		}
		return busyCtx
	}
	t.Cleanup(func() { checkpointRebuildContextHook = prevHook })

	_, err := OpenWithOptions(
		ctx,
		source,
		UpgradeHooks{Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil }},
		StoreOptions{FastTestSync: true},
	)
	close(release)
	if !enteredCheckpoint.Load() {
		t.Fatalf("OpenWithOptions exited before entering checkpointRebuildSource: %v", err)
	}
	if busyCtx == nil || !busyCtx.observedBusy.Load() {
		t.Fatalf("checkpointRebuildSource exited without hitting SQLite busy contention: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenWithOptions under cancelled context = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrStoreIncompatible) {
		t.Fatalf("cancelled checkpointRebuildSource misclassified as store incompatibility: %v", err)
	}
	testutil.FailErr(t, "release persistent writer", <-done)
	assertLegacyStoreUsableAndUpgradable(t, source)
}

func TestSealRebuiltStorePropagatesNonBusyImmediately(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	var active atomic.Bool
	var attempts atomic.Int32
	active.Store(true)
	t.Cleanup(func() { active.Store(false) })
	sqlite.RegisterConnectionHook(func(_ sqlite.ExecQuerierContext, dsn string) error {
		if !active.Load() {
			return nil
		}
		u, err := url.Parse(dsn)
		if err != nil {
			return err
		}
		if filepath.Clean(u.Path) == filepath.Clean(source) && u.RawQuery == rebuildMaintenanceDSNQuery {
			attempts.Add(1)
			return syscall.EIO
		}
		return nil
	})

	err := sealRebuiltStore(t.Context(), source)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("sealRebuiltStore non-busy error = %v, want syscall.EIO", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("sealRebuiltStore non-busy attempts = %d, want 1 (zero retry)", got)
	}
}

func TestSealRebuiltStorePersistentContentionTimeoutPreservesRecoverableStore(t *testing.T) {
	baseNow := time.Unix(0, 0)
	now := baseNow
	deadline := baseNow.Add(sealBusyTimeout)
	var delays []time.Duration
	prevNow := sealBusyNow
	prevWait := sealBusyWait
	sealBusyNow = func() time.Time { return now }
	sealBusyWait = func(waitCtx context.Context, delay time.Duration) error {
		if err := waitCtx.Err(); err != nil {
			return err
		}
		delays = append(delays, delay)
		if delay == sealBusyMaxDelay {
			// Once backoff has reached sealBusyMaxDelay, advance the virtual clock
			// directly to the production sealBusyTimeout deadline so exhaustion is
			// exercised deterministically without wall-clock sleeps or mutating
			// sealBusyTimeout.
			now = deadline
			return nil
		}
		now = now.Add(delay)
		return nil
	}
	t.Cleanup(func() {
		sealBusyNow = prevNow
		sealBusyWait = prevWait
	})

	source := seedDirtyWALLegacyStore(t)
	release := make(chan struct{})
	ready, done := holdReadLockUntil(t, source, release)
	<-ready

	// Persistent contention past sealBusyTimeout must fail cleanly with SQLITE_BUSY
	// without damaging the original store.
	err := sealRebuiltStore(t.Context(), source)
	close(release)
	if !isSQLiteBusy(err) {
		t.Fatalf("sealRebuiltStore under persistent contention = %v, want SQLITE_BUSY", err)
	}
	if errors.Is(err, ErrStoreIncompatible) {
		t.Fatalf("persistent SQLITE_BUSY misclassified as store incompatibility: %v", err)
	}
	wantDelays := []time.Duration{
		sealBusyInitialDelay,
		2 * sealBusyInitialDelay,
		4 * sealBusyInitialDelay,
		8 * sealBusyInitialDelay,
		sealBusyMaxDelay,
	}
	if len(delays) != len(wantDelays) {
		t.Fatalf("sealRebuiltStore persistent contention delays = %v, want %v", delays, wantDelays)
	}
	for i, want := range wantDelays {
		if delays[i] != want {
			t.Fatalf("seal retry delay[%d] = %v, want %v (all=%v)", i, delays[i], want, delays)
		}
	}
	if got := now.Sub(baseNow); got != sealBusyTimeout {
		t.Fatalf("simulated seal retry budget elapsed = %v, want %v", got, sealBusyTimeout)
	}
	testutil.FailErr(t, "release persistent reader", <-done)
	assertLegacyStoreUsableAndUpgradable(t, source)
}
