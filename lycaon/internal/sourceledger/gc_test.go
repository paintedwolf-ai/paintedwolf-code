package sourceledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// agedOrphan plants an object no row names, old enough for a pass to judge.
func agedOrphan(t *testing.T, store *Store, content string) string {
	t.Helper()
	rel, _, _, err := store.Content.Put(t.Context(), sourceblob.ContentSHA([]byte(content)), []byte(content))
	testutil.FailErr(t, "store orphan", err)
	settled := time.Now().Add(-48 * time.Hour)
	testutil.FailErr(t, "age orphan", os.Chtimes(filepath.Join(store.Content.Root(), rel), settled, settled))
	return rel
}

func TestSweepDefersBehindACaptureWithoutHoldingTheLedger(t *testing.T) {
	store, ctx := openLedger(t)
	orphan := agedOrphan(t, store, "written by an interrupted capture\n")
	releaseCapture := store.Content.AcquireReferenceLease()

	err := store.Retention.SweepBlobs(ctx)
	if !errors.Is(err, ErrBlobMaintenanceDeferred) {
		t.Fatalf("sweep during a capture = %v, want ErrBlobMaintenanceDeferred", err)
	}
	if exists, err := store.Content.Exists(orphan); err != nil || !exists {
		t.Fatalf("a deferred sweep removed an object: exists=%v err=%v", exists, err)
	}

	// A turn checkpoint and a record must not wait for the capture.
	done := make(chan error, 1)
	go func() {
		_, err := store.Checkpoints.CreateStructuralCheckpoint(ctx, StructuralCheckpointInput{
			ProjectID: "p1", Kind: CheckpointTurn, Label: "Turn start", SessionID: "s1", Turn: 1,
		})
		if err != nil {
			done <- err
			return
		}
		done <- store.Record(ctx, RecordInput{
			RecordLocation: RecordLocation{RootID: "r1", Path: "a.txt"},
			ProjectID:      "p1",
			Op:             api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
			After: []byte("recorded while a capture runs\n")})
	}()
	select {
	case err := <-done:
		testutil.FailErr(t, "checkpoint and record during a capture", err)
	case <-t.Context().Done():
		t.Fatal("a checkpoint waited behind a capture the sweep was deferred by")
	}

	releaseCapture()
	testutil.FailErr(t, "sweep after the capture", store.Retention.SweepBlobs(ctx))
	if exists, err := store.Content.Exists(orphan); err != nil || exists {
		t.Fatalf("orphan survived the sweep: exists=%v err=%v", exists, err)
	}
}

func TestSweepJudgesEveryShardAndDrainsTheQueue(t *testing.T) {
	store, ctx := openLedger(t)
	first := agedOrphan(t, store, "orphan one\n")
	second := agedOrphan(t, store, "orphan two\n")
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "kept.txt"},
		ProjectID:      "p1",
		Op:             api.SourceChangeOpCreate, Origin: api.SourceChangeOriginAgent,
		After: []byte("referenced by a version\n")})
	var keptSHA string
	testutil.FailErr(t, "load kept hash", store.sqlDB.QueryRowContext(ctx,
		`SELECT content_sha256 FROM source_versions WHERE path = 'kept.txt'`).Scan(&keptSHA))
	kept, err := store.queries.GetSourceBlobObject(ctx, keptSHA)
	testutil.FailErr(t, "load kept object", err)
	settled := time.Now().Add(-48 * time.Hour)
	testutil.FailErr(t, "age kept object", os.Chtimes(filepath.Join(store.Content.Root(), kept.StorageRelpath), settled, settled))

	testutil.FailErr(t, "sweep", store.Retention.SweepBlobs(ctx))
	for _, rel := range []string{first, second} {
		if exists, err := store.Content.Exists(rel); err != nil || exists {
			t.Fatalf("orphan %s survived: exists=%v err=%v", rel, exists, err)
		}
	}
	if exists, err := store.Content.Exists(kept.StorageRelpath); err != nil || !exists {
		t.Fatalf("referenced object removed: exists=%v err=%v", exists, err)
	}
	var queued int
	testutil.FailErr(t, "count queue", store.sqlDB.QueryRowContext(ctx,
		`SELECT count(*) FROM source_blob_reclaim_queue`).Scan(&queued))
	if queued != 0 {
		t.Fatalf("reclaim queue kept %d settled candidates", queued)
	}
}

func TestMaintenanceDefersUntilPreparedRecordCommits(t *testing.T) {
	store, ctx := openLedger(t)
	content := []byte("recorded through a caller transaction\n")
	sha := sourceblob.ContentSHA(content)
	// An unreferenced, reclaimable object the pending record is about to reuse.
	rel, stored, oids, err := store.Content.Put(t.Context(), sha, content)
	testutil.FailErr(t, "store object", err)
	settled := time.Now().Add(-48 * time.Hour)
	testutil.FailErr(t, "age object", os.Chtimes(filepath.Join(store.Content.Root(), rel), settled, settled))
	testutil.FailErr(t, "index object", store.queries.UpsertSourceBlobObject(ctx, db.UpsertSourceBlobObjectParams{
		Sha256: sha, Size: int64(len(content)), StoredSize: stored, StorageRelpath: rel,
		GitOidSha1: oids.SHA1, GitOidSha256: oids.SHA256,
	}))

	prepared, err := store.Prepare(ctx, []RecordInput{{RecordLocation: RecordLocation{RootID: "r1", Path: "joined.txt"}, ProjectID: "p1", Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginUser, After: content}})
	testutil.FailErr(t, "prepare", err)
	defer prepared.Close()
	if err := store.Retention.SweepBlobs(ctx); !errors.Is(err, ErrBlobMaintenanceDeferred) {
		t.Fatalf("sweep during preparation: %v", err)
	}
	tx, err := store.sqlDB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer tx.Rollback()
	_, err = prepared.CommitTx(ctx, tx)
	testutil.FailErr(t, "record", err)
	if err := store.Retention.SweepBlobs(ctx); !errors.Is(err, ErrBlobMaintenanceDeferred) {
		t.Fatalf("sweep during transaction: %v", err)
	}
	testutil.FailErr(t, "commit", tx.Commit())
	prepared.Close()
	testutil.FailErr(t, "sweep after commit", store.Retention.SweepBlobs(ctx))
	if exists, err := store.Content.Exists(rel); err != nil || !exists {
		t.Fatalf("object a committed version references was reclaimed: exists=%v err=%v", exists, err)
	}
	if _, err := store.queries.GetSourceBlobObject(ctx, sha); err != nil {
		t.Fatalf("referenced object row lost: %v", err)
	}
}

func TestRunBlobGCRetriesADeferredSweep(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, ctx := openLedger(t)
		orphan := agedOrphan(t, store, "waits for the capture to end\n")
		releaseCapture := store.Content.AcquireReferenceLease()

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- store.Retention.RunBlobGC(runCtx, time.Hour, 5*time.Millisecond) }()

		time.Sleep(100 * time.Millisecond)
		synctest.Wait()
		if exists, err := store.Content.Exists(orphan); err != nil || !exists {
			t.Fatalf("gc removed an object during a capture: exists=%v err=%v", exists, err)
		}
		releaseCapture()
		retryDeadline := time.Now().Add(5 * time.Second)
		for {
			exists, err := store.Content.Exists(orphan)
			testutil.FailErr(t, "stat orphan", err)
			if !exists {
				break
			}
			if time.Now().After(retryDeadline) || t.Context().Err() != nil {
				cancel()
				<-stopped
				t.Fatal("gc did not retry deferred sweep promptly before normal sweep interval")
			}
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
		stopTimer := time.NewTimer(5 * time.Second)
		defer stopTimer.Stop()
		select {
		case err := <-stopped:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("gc stopped with %v, want context.Canceled", err)
			}
		case <-stopTimer.C:
			t.Fatal("gc did not stop promptly after context cancellation")
		case <-t.Context().Done():
			t.Fatal("gc did not stop with its context")
		}
	})
}

func TestInventoryPassCompletesWhenItsRepairIsDeferred(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600))
	releaseCapture := store.Content.AcquireReferenceLease()
	defer releaseCapture()
	testutil.FailErr(t, "inventory during another capture", store.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID: "p1", Roots: []RootSpec{{ID: "r1", Path: root}}, Force: true, Wait: true,
	}))
	state, err := store.Inventory.InventoryState(ctx, "p1", "", 0)
	testutil.FailErr(t, "inventory state", err)
	if state.Phase != InventoryReady || state.FileCount != 1 {
		t.Fatalf("inventory = %+v, want ready with one file", state)
	}
}
