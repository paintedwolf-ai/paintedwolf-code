package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func enableDirtyWAL(t *testing.T, source string) {
	t.Helper()
	writer, err := openCounted(fileDSN(source, writerDSNQuery), nil)
	testutil.FailErr(t, "open legacy WAL writer", err)
	var mode string
	testutil.FailErr(t, "enable WAL mode", writer.QueryRowContext(t.Context(), `PRAGMA journal_mode=WAL`).Scan(&mode))
	if mode != "wal" {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}
	_, err = writer.ExecContext(t.Context(), `PRAGMA wal_autocheckpoint=0`)
	testutil.FailErr(t, "disable autocheckpoint", err)
	_, err = writer.ExecContext(t.Context(), `INSERT OR REPLACE INTO store_meta(key, value) VALUES('d244_wal_probe', '1')`)
	testutil.FailErr(t, "write uncheckpointed WAL frame", err)
	// Hold a read-only snapshot open while closing the writer so SQLite does
	// not checkpoint and truncate the WAL when the writer exits.
	reader, err := openCounted(fileDSN(source, readerDSNQuery), nil)
	testutil.FailErr(t, "open WAL pin reader", err)
	tx, err := reader.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "pin WAL read snapshot", err)
	var seen int
	testutil.FailErr(t, "materialize WAL snapshot", tx.QueryRowContext(t.Context(), `SELECT count(*) FROM store_meta`).Scan(&seen))
	testutil.FailErr(t, "close WAL writer", writer.Close())
	testutil.FailErr(t, "release WAL pin tx", tx.Rollback())
	testutil.FailErr(t, "close WAL pin reader", reader.Close())
	info, err := os.Stat(source + "-wal")
	testutil.FailErr(t, "stat uncheckpointed WAL", err)
	if info.Size() == 0 {
		t.Fatalf("expected nonempty WAL file after writer close, got 0 bytes")
	}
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

type lockHolder struct {
	releaseOnce sync.Once
	releaseCh   chan struct{}
	done        <-chan error
	joined      bool
	joinErr     error
}

func startReadLockHolder(t *testing.T, dbPath string) *lockHolder {
	t.Helper()
	h := &lockHolder{releaseCh: make(chan struct{})}
	var ready <-chan struct{}
	ready, h.done = holdReadLockUntil(t, dbPath, h.releaseCh)
	<-ready
	t.Cleanup(func() { h.releaseAndJoin(t, "cleanup reader lock holder") })
	return h
}

func startWriteLockHolder(t *testing.T, dbPath string) *lockHolder {
	t.Helper()
	h := &lockHolder{releaseCh: make(chan struct{})}
	var ready <-chan struct{}
	ready, h.done = holdWriteLockUntil(t, dbPath, h.releaseCh)
	<-ready
	t.Cleanup(func() { h.releaseAndJoin(t, "cleanup writer lock holder") })
	return h
}

func (h *lockHolder) release() {
	h.releaseOnce.Do(func() { close(h.releaseCh) })
}

func (h *lockHolder) releaseAndJoin(t *testing.T, label string) {
	t.Helper()
	h.release()
	if !h.joined {
		h.joinErr = <-h.done
		h.joined = true
	}
	testutil.FailErr(t, label, h.joinErr)
}

func TestSealRebuiltStoreWaitsForTransientReaderLock(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	holder := startReadLockHolder(t, source)

	var busyHits atomic.Int32
	policy := &rebuildBusyPolicy{
		onBusy: func(op string) {
			if op == "seal" {
				busyHits.Add(1)
				holder.release()
			}
		},
	}

	if err := sealRebuiltStoreWithPolicy(t.Context(), source, policy); err != nil {
		t.Fatalf("sealRebuiltStore failed under transient reader lock: %v", err)
	}
	if got := busyHits.Load(); got < 1 {
		t.Fatalf("sealRebuiltStore busy observations = %d, want >= 1 under transient reader lock", got)
	}
	holder.releaseAndJoin(t, "release transient reader")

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
	holder := startWriteLockHolder(t, source)

	var busyHits atomic.Int32
	var finalResult WALCheckpoint
	var hasFinal atomic.Bool
	policy := &rebuildBusyPolicy{
		onBusy: func(op string) {
			if op == "checkpoint" {
				busyHits.Add(1)
				holder.release()
			}
		},
		checkpoint: func(ctx context.Context, db DBTX, mode WALCheckpointMode) (WALCheckpoint, error) {
			res, err := checkpointDatabase(ctx, db, mode)
			if err == nil {
				finalResult = res
				hasFinal.Store(true)
			}
			return res, err
		},
	}

	if err := checkpointRebuildSource(t.Context(), source, policy); err != nil {
		t.Fatalf("checkpointRebuildSource failed under transient writer lock: %v", err)
	}
	if got := busyHits.Load(); got < 1 {
		t.Fatalf("checkpointRebuildSource busy observations = %d, want >= 1 under transient writer lock", got)
	}
	if !hasFinal.Load() || !finalResult.Complete() {
		t.Fatalf("checkpointRebuildSource succeeded without a complete checkpoint: result=%+v", finalResult)
	}
	holder.releaseAndJoin(t, "release transient writer")

	// A non-busy but incomplete checkpoint after contention must still be rejected.
	attempts := 0
	incompletePolicy := &rebuildBusyPolicy{
		wait: func(context.Context, time.Duration) error { return nil },
		checkpoint: func(context.Context, DBTX, WALCheckpointMode) (WALCheckpoint, error) {
			attempts++
			if attempts == 1 {
				return WALCheckpoint{Busy: true, LogFrames: 4, CheckpointedFrames: 0}, nil
			}
			return WALCheckpoint{Busy: false, LogFrames: 4, CheckpointedFrames: 2}, nil
		},
	}
	if err := checkpointRebuildSource(t.Context(), source, incompletePolicy); err == nil {
		t.Fatal("checkpointRebuildSource accepted an incomplete non-busy checkpoint after busy contention")
	}
	if attempts != 2 {
		t.Fatalf("incomplete checkpoint attempts = %d, want 2", attempts)
	}
}

func TestUpgradeRetainedWaitsForTransientSourceLock(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	holder := startReadLockHolder(t, source)

	// A held WAL reader prevents sealRebuiltStore from switching the source
	// store from WAL to DELETE journal mode (SQLITE_BUSY); release only after
	// sealRebuiltStore observes that real contention.
	var busyHits atomic.Int32
	hooks := UpgradeHooks{
		Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil },
		rebuildBusy: &rebuildBusyPolicy{
			onBusy: func(op string) {
				if op == "seal" {
					busyHits.Add(1)
					holder.release()
				}
			},
		},
	}

	store, err := OpenWithOptions(
		t.Context(),
		source,
		hooks,
		StoreOptions{FastTestSync: true},
	)
	if err != nil {
		t.Fatalf("OpenWithOptions failed upgrading WAL store under transient lock: %v", err)
	}
	defer func() { _ = store.Close() }()
	if got := busyHits.Load(); got < 1 {
		t.Fatalf("OpenWithOptions seal busy observations = %d, want >= 1 under transient source lock", got)
	}
	holder.releaseAndJoin(t, "release transient reader")

	var integrity string
	testutil.FailErr(t, "integrity_check upgraded store", store.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity))
	if integrity != "ok" {
		t.Fatalf("upgraded store integrity_check = %q, want ok", integrity)
	}
	var rev int
	testutil.FailErr(t, "read upgraded user_version", store.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&rev))
	if rev != SchemaVersion {
		t.Fatalf("upgraded schema version = %d, want %d (dir=%s)", rev, SchemaVersion, filepath.Dir(source))
	}
	var probe string
	testutil.FailErr(t, "read preserved WAL probe row", store.QueryRowContext(t.Context(), `SELECT value FROM store_meta WHERE key = 'd244_wal_probe'`).Scan(&probe))
	if probe != "1" {
		t.Fatalf("upgraded store WAL probe = %q, want 1", probe)
	}
}

func TestUpgradeReleased102StoreWaitsForTransientWALLock(t *testing.T) {
	source := copyReleasedStore(t, "1.0.2")
	enableDirtyWAL(t, source)
	holder := startReadLockHolder(t, source)

	// A held WAL reader prevents sealRebuiltStore from switching the 1.0.2
	// source store from WAL to DELETE journal mode (SQLITE_BUSY); release only
	// after sealRebuiltStore observes that real contention.
	var busyHits atomic.Int32
	hooks := UpgradeHooks{
		Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil },
		rebuildBusy: &rebuildBusyPolicy{
			onBusy: func(op string) {
				if op == "seal" {
					busyHits.Add(1)
					holder.release()
				}
			},
		},
	}

	store, err := OpenWithOptions(
		t.Context(),
		source,
		hooks,
		StoreOptions{FastTestSync: true},
	)
	testutil.FailErr(t, "upgrade 1.0.2 WAL store under transient lock", err)
	defer func() { _ = store.Close() }()
	if got := busyHits.Load(); got < 1 {
		t.Fatalf("OpenWithOptions 1.0.2 seal busy observations = %d, want >= 1 under transient WAL lock", got)
	}
	holder.releaseAndJoin(t, "release transient reader")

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

func TestSealRebuiltStoreHonorsContextCancelWhileBusy(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	holder := startReadLockHolder(t, source)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var busyHits atomic.Int32
	baseNow := time.Unix(0, 0)
	policy := &rebuildBusyPolicy{
		now: func() time.Time { return baseNow },
		onBusy: func(op string) {
			if op == "seal" {
				busyHits.Add(1)
				cancel()
			}
		},
	}

	err := sealRebuiltStoreWithPolicy(ctx, source, policy)
	holder.release()
	if got := busyHits.Load(); got != 1 {
		t.Fatalf("sealRebuiltStore busy observations = %d, want 1 before cancellation", got)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("sealRebuiltStore under cancelled context = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrStoreIncompatible) {
		t.Fatalf("cancelled sealRebuiltStore misclassified as store incompatibility: %v", err)
	}
	holder.releaseAndJoin(t, "release transient reader")
	assertLegacyStoreUsableAndUpgradable(t, source)
}

func TestCheckpointRebuildSourceHonorsContextCancelWhileBusy(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	holder := startWriteLockHolder(t, source)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	var busyHits atomic.Int32
	baseNow := time.Unix(0, 0)
	hooks := UpgradeHooks{
		Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil },
		rebuildBusy: &rebuildBusyPolicy{
			now: func() time.Time { return baseNow },
			onBusy: func(op string) {
				if op == "checkpoint" {
					busyHits.Add(1)
					cancel()
				}
			},
		},
	}

	_, err := OpenWithOptions(
		ctx,
		source,
		hooks,
		StoreOptions{FastTestSync: true},
	)
	holder.release()
	if got := busyHits.Load(); got != 1 {
		t.Fatalf("checkpointRebuildSource busy observations = %d, want 1 before cancellation (err=%v)", got, err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("OpenWithOptions under cancelled context = %v, want context.Canceled", err)
	}
	if errors.Is(err, ErrStoreIncompatible) {
		t.Fatalf("cancelled checkpointRebuildSource misclassified as store incompatibility: %v", err)
	}
	holder.releaseAndJoin(t, "release persistent writer")
	assertLegacyStoreUsableAndUpgradable(t, source)
}

func TestSealRebuiltStorePropagatesNonBusyImmediately(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	var attempts atomic.Int32
	var busyHits atomic.Int32
	var waitCalls atomic.Int32
	policy := &rebuildBusyPolicy{
		sealStep: func(_ context.Context, _ *sql.DB) (string, error) {
			attempts.Add(1)
			return "", syscall.EIO
		},
		onBusy: func(string) { busyHits.Add(1) },
		wait: func(context.Context, time.Duration) error {
			waitCalls.Add(1)
			return errors.New("unexpected retry wait on non-busy seal error")
		},
	}

	err := sealRebuiltStoreWithPolicy(t.Context(), source, policy)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("sealRebuiltStore non-busy error = %v, want syscall.EIO", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("sealRebuiltStore non-busy attempts = %d, want 1 (zero retry)", got)
	}
	if got := busyHits.Load(); got != 0 {
		t.Fatalf("sealRebuiltStore non-busy busy observations = %d, want 0", got)
	}
	if got := waitCalls.Load(); got != 0 {
		t.Fatalf("sealRebuiltStore non-busy wait calls = %d, want 0", got)
	}
}

func TestSealRebuiltStorePersistentContentionTimeoutPreservesRecoverableStore(t *testing.T) {
	baseNow := time.Unix(0, 0)
	now := baseNow
	deadline := baseNow.Add(sealBusyTimeout)
	var delays []time.Duration
	policy := &rebuildBusyPolicy{
		now: func() time.Time { return now },
		wait: func(waitCtx context.Context, delay time.Duration) error {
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
		},
	}

	source := seedDirtyWALLegacyStore(t)
	holder := startReadLockHolder(t, source)

	// Persistent contention past sealBusyTimeout must fail cleanly with SQLITE_BUSY
	// without damaging the original store.
	err := sealRebuiltStoreWithPolicy(t.Context(), source, policy)
	holder.release()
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
	holder.releaseAndJoin(t, "release persistent reader")
	assertLegacyStoreUsableAndUpgradable(t, source)
}

func TestCheckpointRebuildSourcePropagatesNonBusyImmediately(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	var attempts atomic.Int32
	var busyHits atomic.Int32
	var waitCalls atomic.Int32
	policy := &rebuildBusyPolicy{
		checkpoint: func(_ context.Context, _ DBTX, mode WALCheckpointMode) (WALCheckpoint, error) {
			if mode != WALCheckpointTruncate {
				t.Errorf("checkpointRebuildSource mode = %q, want %q", mode, WALCheckpointTruncate)
			}
			attempts.Add(1)
			return WALCheckpoint{}, syscall.EIO
		},
		onBusy: func(string) { busyHits.Add(1) },
		wait: func(context.Context, time.Duration) error {
			waitCalls.Add(1)
			return errors.New("unexpected retry wait on non-busy checkpoint error")
		},
	}

	err := checkpointRebuildSource(t.Context(), source, policy)
	if !errors.Is(err, syscall.EIO) {
		t.Fatalf("checkpointRebuildSource non-busy error = %v, want syscall.EIO", err)
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("checkpointRebuildSource non-busy attempts = %d, want 1 (zero retry)", got)
	}
	if got := busyHits.Load(); got != 0 {
		t.Fatalf("checkpointRebuildSource non-busy busy observations = %d, want 0", got)
	}
	if got := waitCalls.Load(); got != 0 {
		t.Fatalf("checkpointRebuildSource non-busy wait calls = %d, want 0", got)
	}
}

func TestCheckpointRebuildSourcePersistentContentionExhaustsBudgetPreservingStore(t *testing.T) {
	baseNow := time.Unix(0, 0)
	now := baseNow
	deadline := baseNow.Add(sealBusyTimeout)
	var delays []time.Duration
	var busyHits atomic.Int32
	policy := &rebuildBusyPolicy{
		now: func() time.Time { return now },
		onBusy: func(op string) {
			if op == "checkpoint" {
				busyHits.Add(1)
			}
		},
		wait: func(waitCtx context.Context, delay time.Duration) error {
			if err := waitCtx.Err(); err != nil {
				return err
			}
			delays = append(delays, delay)
			if delay == sealBusyMaxDelay {
				now = deadline
				return nil
			}
			now = now.Add(delay)
			return nil
		},
	}

	source := seedDirtyWALLegacyStore(t)
	holder := startWriteLockHolder(t, source)

	err := checkpointRebuildSource(t.Context(), source, policy)
	holder.release()
	if err == nil {
		t.Fatalf("checkpointRebuildSource under persistent contention succeeded, want error")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("checkpointRebuildSource persistent contention returned context error %v, want busy exhaustion", err)
	}
	if errors.Is(err, ErrStoreIncompatible) {
		t.Fatalf("persistent checkpoint contention misclassified as store incompatibility: %v", err)
	}
	wantDelays := []time.Duration{
		sealBusyInitialDelay,
		2 * sealBusyInitialDelay,
		4 * sealBusyInitialDelay,
		8 * sealBusyInitialDelay,
		sealBusyMaxDelay,
	}
	if len(delays) != len(wantDelays) {
		t.Fatalf("checkpointRebuildSource persistent contention delays = %v, want %v", delays, wantDelays)
	}
	for i, want := range wantDelays {
		if delays[i] != want {
			t.Fatalf("checkpoint retry delay[%d] = %v, want %v (all=%v)", i, delays[i], want, delays)
		}
	}
	if got := busyHits.Load(); got != int32(len(wantDelays)+1) {
		t.Fatalf("checkpointRebuildSource busy observations = %d, want %d", got, len(wantDelays)+1)
	}
	if got := now.Sub(baseNow); got != sealBusyTimeout {
		t.Fatalf("simulated checkpoint retry budget elapsed = %v, want %v", got, sealBusyTimeout)
	}
	holder.releaseAndJoin(t, "release persistent writer")
	assertLegacyStoreUsableAndUpgradable(t, source)
}
