package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func seedDirtyWALLegacyStore(t *testing.T) string {
	t.Helper()
	source, _ := seedLegacyManifestStore(t, t.TempDir(), map[string]int{"/work/a": 3})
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
	return source
}

func holdTransientReadLock(t *testing.T, dbPath string, hold time.Duration) (started <-chan struct{}, done <-chan error) {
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
		time.Sleep(hold)
		_ = tx.Rollback()
		finished <- conn.Close()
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
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		conn, err := openCounted(fileDSN(source, writerDSNQuery), nil)
		if err != nil {
			close(ready)
			done <- err
			return
		}
		tx, err := conn.BeginTx(context.Background(), nil)
		if err != nil {
			_ = conn.Close()
			close(ready)
			done <- err
			return
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO store_meta(key, value) VALUES('d244_writer_hold', '1')`); err != nil {
			_ = tx.Rollback()
			_ = conn.Close()
			close(ready)
			done <- err
			return
		}
		close(ready)
		time.Sleep(150 * time.Millisecond)
		if err := tx.Commit(); err != nil {
			_ = conn.Close()
			done <- err
			return
		}
		done <- conn.Close()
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

func TestSealRebuiltStoreHonorsContextCancelWhileBusy(t *testing.T) {
	source := seedDirtyWALLegacyStore(t)
	ready, done := holdTransientReadLock(t, source, 400*time.Millisecond)
	<-ready

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := sealRebuiltStore(ctx, source)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sealRebuiltStore under cancelled context = %v, want context.DeadlineExceeded", err)
	}
	testutil.FailErr(t, "release transient reader", <-done)
}
