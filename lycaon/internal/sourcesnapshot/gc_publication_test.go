package sourcesnapshot

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/timelayout"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPublicationDoesNotRunMaintenance(t *testing.T) {
	s := openSnapshotStore(t)
	_, err := s.db.ExecContext(t.Context(), `INSERT INTO source_manifest_staging
 (build_id,path,identity,size,mode) VALUES ('previous-process','orphan','stat',0,0)`)
	testutil.FailErr(t, "seed interrupted build", err)
	_, err = s.db.ExecContext(t.Context(), `CREATE TRIGGER refuse_staging_cleanup BEFORE DELETE ON source_manifest_staging
 BEGIN SELECT RAISE(ABORT, 'maintenance fixture'); END`)
	testutil.FailErr(t, "install maintenance fault", err)
	snapshot, err := s.Ensure(t.Context(), Request{Roots: []Root{{Path: t.TempDir()}}})
	testutil.FailErr(t, "publish empty root", err)
	if snapshot.ID == "" || snapshot.FileCount != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if got := countRows(t, s, `SELECT COUNT(*) FROM source_manifest_staging`); got != 1 {
		t.Fatalf("publication reclaimed %d staging rows", 1-got)
	}
	if _, err := s.Sweep(t.Context(), time.Now().Add(-Retention)); err == nil {
		t.Fatal("maintenance fault was not exercised")
	}
}

func TestSweepAdmissionAndCancellation(t *testing.T) {
	s := openSnapshotStore(t)
	s.sweepMu.Lock()
	if _, err := s.Sweep(t.Context(), time.Now()); !errors.Is(err, ErrSweepInProgress) {
		t.Fatalf("concurrent sweep = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Sweep(ctx, time.Now()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled sweep = %v", err)
	}
	s.sweepMu.Unlock()
	var absent *Store
	_, err := absent.Sweep(t.Context(), time.Now())
	testutil.FailErr(t, "absent store", err)
}

func TestSweepCandidatePagesIncludeRetainedRows(t *testing.T) {
	s := openSnapshotStore(t)
	ctx := t.Context()
	old := timelayout.Format(time.Now().Add(-2 * Retention))
	now := timelayout.Format(time.Now())
	_, err := s.db.ExecContext(ctx, `INSERT INTO source_snapshots
 (id,roots_key,merkle_sha256,file_count,total_bytes,created_ts) VALUES ('a','root','a',0,0,?)`, old)
	testutil.FailErr(t, "seed retained snapshot", err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO source_snapshot_heads (roots_key,snapshot_id,published_ts) VALUES ('root','a',?)`, now)
	testutil.FailErr(t, "retain snapshot", err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO source_manifests (id,entry_count,total_bytes) VALUES ('a',1,0),('z',1,0)`)
	testutil.FailErr(t, "seed manifests", err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO source_snapshot_roots (snapshot_id,root_path,ordinal,manifest_id) VALUES ('a','/root',0,'a')`)
	testutil.FailErr(t, "retain manifest", err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO source_manifest_chunks (id,content_id,entry_count,total_bytes,hashed_count) VALUES ('a','a',1,0,0),('z','z',1,0,0)`)
	testutil.FailErr(t, "seed chunks", err)
	_, err = s.db.ExecContext(ctx, `INSERT INTO source_manifest_layout (manifest_id,first_path,chunk_id) VALUES ('a','file','a')`)
	testutil.FailErr(t, "retain chunk", err)
	manifests, err := s.queries.ListSourceManifestSweepCandidates(ctx, db.ListSourceManifestSweepCandidatesParams{BatchLimit: 1})
	testutil.FailErr(t, "manifest candidate page", err)
	if len(manifests) != 1 || manifests[0].ID != "a" {
		t.Fatalf("candidate scan skipped retained row: %v", manifests)
	}
	chunks, err := s.queries.ListSourceChunkSweepCandidates(ctx, db.ListSourceChunkSweepCandidatesParams{BatchLimit: 1})
	testutil.FailErr(t, "chunk candidate page", err)
	if len(chunks) != 1 || chunks[0].ID != "a" {
		t.Fatalf("candidate scan skipped retained chunk: %v", chunks)
	}
	snapshots, err := s.queries.ListSourceSnapshotSweepCandidates(ctx, db.ListSourceSnapshotSweepCandidatesParams{CreatedBefore: now, BatchLimit: 1})
	testutil.FailErr(t, "snapshot candidate page", err)
	if len(snapshots) != 1 || snapshots[0].ID != "a" {
		t.Fatalf("candidate scan skipped retained snapshot: %v", snapshots)
	}
	_, err = s.Sweep(ctx, time.Now().Add(-Retention))
	testutil.FailErr(t, "sweep", err)
	for _, table := range []string{"source_snapshots", "source_manifests", "source_manifest_chunks"} {
		if got := countRows(t, s, "SELECT COUNT(*) FROM "+table); got != 1 {
			t.Fatalf("%s retained rows = %d", table, got)
		}
	}
}

func TestSweepStagingKeepsActiveProcessAcrossPages(t *testing.T) {
	s := openSnapshotStore(t)
	ctx := t.Context()
	_, err := s.db.ExecContext(ctx, `WITH RECURSIVE entries(n) AS (
 SELECT 1 UNION ALL SELECT n+1 FROM entries WHERE n < ?)
 INSERT INTO source_manifest_staging (build_id,path,identity,size,mode)
 SELECT 'previous-process',printf('%06d',n),'stat',0,0 FROM entries`, 2*stagingPage+1)
	testutil.FailErr(t, "seed abandoned pages", err)
	activeBuild := newBuildID()
	activePin := s.pins.holdManifests()
	activePin.addBuild(activeBuild)
	defer activePin.release()
	_, err = s.db.ExecContext(ctx, `INSERT INTO source_manifest_staging (build_id,path,identity,size,mode)
 VALUES (?, 'active', 'stat', 0, 0)`, activeBuild)
	testutil.FailErr(t, "seed active build", err)
	_, err = s.Sweep(ctx, time.Now())
	testutil.FailErr(t, "sweep staging", err)
	if got := countRows(t, s, `SELECT COUNT(*) FROM source_manifest_staging`); got != 1 {
		t.Fatalf("staging rows = %d, want active build only", got)
	}
	var path string
	testutil.FailErr(t, "read retained staging", s.db.QueryRowContext(ctx, `SELECT path FROM source_manifest_staging`).Scan(&path))
	if path != "active" {
		t.Fatalf("retained staging = %q", path)
	}
}

func sweepCycleAt(t *testing.T, s *Store, cutoff time.Time) SweepReport {
	t.Helper()
	var total SweepReport
	for range 10000 {
		report, err := s.Sweep(t.Context(), cutoff)
		testutil.FailErr(t, "sweep admission at cutoff", err)
		total.HeadsExpired += report.HeadsExpired
		total.SnapshotsDeleted += report.SnapshotsDeleted
		if report.CycleComplete {
			return total
		}
	}
	t.Fatal("sweep cycle made no end")
	return total
}

func TestSnapshotRepublishSkipsUnchangedHeadUpdate(t *testing.T) {
	store := openSnapshotStore(t)
	ctx := t.Context()
	root := t.TempDir()
	coverRoot(t, root)
	writeSource(t, root, "main.go", "first\n")
	request := Request{Roots: []Root{{Path: root}}}

	first, err := store.Ensure(ctx, request)
	testutil.FailErr(t, "publish initial snapshot", err)

	freshSentinel := timelayout.Format(time.Now().UTC().Add(-time.Hour))
	_, err = store.db.ExecContext(ctx, `CREATE TABLE head_update_witness (snapshot_id TEXT NOT NULL)`)
	testutil.FailErr(t, "create witness table", err)
	_, err = store.db.ExecContext(ctx, `
		CREATE TRIGGER watch_head_updates AFTER UPDATE ON source_snapshot_heads
		BEGIN
			INSERT INTO head_update_witness (snapshot_id) VALUES (NEW.snapshot_id);
		END`)
	testutil.FailErr(t, "create witness trigger", err)
	_, err = store.db.ExecContext(ctx, `UPDATE source_snapshot_heads SET published_ts = ? WHERE roots_key = ?`, freshSentinel, first.RootsKey)
	testutil.FailErr(t, "set fresh sentinel timestamp", err)
	_, err = store.db.ExecContext(ctx, `DELETE FROM head_update_witness`)
	testutil.FailErr(t, "reset witness", err)

	// VerifyContent forces a full capture and publish through head renewal.
	same, err := store.Ensure(ctx, Request{Roots: []Root{{Path: root}}, Verify: VerifyContent})
	testutil.FailErr(t, "republish unchanged fresh snapshot", err)
	if same.ID != first.ID {
		t.Fatalf("unchanged snapshot id = %q, want %q", same.ID, first.ID)
	}
	if updates := countRows(t, store, `SELECT count(*) FROM head_update_witness`); updates != 0 {
		t.Fatalf("unchanged fresh snapshot fired %d head updates, want 0", updates)
	}
	var unchangedTS string
	testutil.FailErr(t, "read unchanged published_ts",
		store.db.QueryRowContext(ctx, `SELECT published_ts FROM source_snapshot_heads WHERE roots_key = ?`, first.RootsKey).Scan(&unchangedTS))
	if unchangedTS != freshSentinel {
		t.Fatalf("unchanged fresh published_ts = %q, want sentinel %q", unchangedTS, freshSentinel)
	}

	writeSource(t, root, "main.go", "second\n")
	notifyChange(root, "main.go")
	second, err := store.Ensure(ctx, request)
	testutil.FailErr(t, "publish changed snapshot", err)
	if second.ID == first.ID {
		t.Fatal("changed source reused previous snapshot id")
	}
	if updates := countRows(t, store, `SELECT count(*) FROM head_update_witness`); updates != 1 {
		t.Fatalf("changed snapshot fired %d head updates, want 1", updates)
	}
	var witnessID, changedTS string
	testutil.FailErr(t, "read witness row",
		store.db.QueryRowContext(ctx, `SELECT snapshot_id FROM head_update_witness`).Scan(&witnessID))
	testutil.FailErr(t, "read changed published_ts",
		store.db.QueryRowContext(ctx, `SELECT published_ts FROM source_snapshot_heads WHERE roots_key = ?`, first.RootsKey).Scan(&changedTS))
	if witnessID != second.ID || changedTS == freshSentinel {
		t.Fatalf("changed head witness=(%q, %q), want id %q and refreshed timestamp", witnessID, changedTS, second.ID)
	}
}

func TestSnapshotAgedActiveHeadRenewsBeforeSweepWhileIdleHeadExpires(t *testing.T) {
	store := openSnapshotStore(t)
	ctx := t.Context()

	activeRoot := t.TempDir()
	idleRoot := t.TempDir()
	coverRoot(t, activeRoot)
	coverRoot(t, idleRoot)
	writeSource(t, activeRoot, "active.go", "package active\n")
	writeSource(t, idleRoot, "idle.go", "package idle\n")

	activeSnap, err := store.Ensure(ctx, Request{Roots: []Root{{Path: activeRoot}}})
	testutil.FailErr(t, "publish active snapshot", err)
	idleSnap, err := store.Ensure(ctx, Request{Roots: []Root{{Path: idleRoot}}})
	testutil.FailErr(t, "publish idle snapshot", err)

	// Age activeRoot into the pre-expiry renewal window and idleRoot past expiry.
	now := time.Now().UTC()
	inRenewalTS := timelayout.Format(now.Add(-3 * Retention / 4))
	expiredTS := timelayout.Format(now.Add(-2 * Retention))
	_, err = store.db.ExecContext(ctx, `UPDATE source_snapshots SET created_ts = ? WHERE id = ?`, inRenewalTS, activeSnap.ID)
	testutil.FailErr(t, "age active snapshot created_ts", err)
	_, err = store.db.ExecContext(ctx, `UPDATE source_snapshot_heads SET published_ts = ? WHERE roots_key = ?`, inRenewalTS, activeSnap.RootsKey)
	testutil.FailErr(t, "age active head published_ts", err)
	_, err = store.db.ExecContext(ctx, `UPDATE source_snapshots SET created_ts = ? WHERE id = ?`, expiredTS, idleSnap.ID)
	testutil.FailErr(t, "age idle snapshot created_ts", err)
	_, err = store.db.ExecContext(ctx, `UPDATE source_snapshot_heads SET published_ts = ? WHERE roots_key = ?`, expiredTS, idleSnap.RootsKey)
	testutil.FailErr(t, "age idle head published_ts", err)

	// Republish only the active unchanged root before its original expiry.
	renewed, err := store.Ensure(ctx, Request{Roots: []Root{{Path: activeRoot}}, Verify: VerifyContent})
	testutil.FailErr(t, "republish active snapshot inside renewal window", err)
	if renewed.ID != activeSnap.ID {
		t.Fatalf("renewed snapshot id = %q, want %q", renewed.ID, activeSnap.ID)
	}

	// Sweep past activeRoot's original expiry while keeping its renewed window live.
	report := sweepCycleAt(t, store, now.Add(-Retention/2))
	if report.HeadsExpired != 1 || report.SnapshotsDeleted != 1 {
		t.Fatalf("sweep report = %+v, want 1 expired head and 1 deleted snapshot (idle only)", report)
	}
	if _, err := store.Get(ctx, idleSnap.ID); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("genuinely idle snapshot survived sweep: err=%v", err)
	}
	if headID, err := store.HeadIDForPath(ctx, idleRoot); err != nil || headID != "" {
		t.Fatalf("genuinely idle head survived sweep: headID=%q err=%v", headID, err)
	}
	if headID, err := store.HeadIDForPath(ctx, activeRoot); err != nil || headID != activeSnap.ID {
		t.Fatalf("renewed active head = %q err=%v, want %q", headID, err, activeSnap.ID)
	}
	loaded, err := store.Get(ctx, activeSnap.ID)
	testutil.FailErr(t, "read renewed active snapshot after sweep", err)
	entry := lookupEntry(t, store, loaded, "active.go")
	raw, err := store.Bytes(ctx, entry)
	testutil.FailErr(t, "read bytes from renewed active snapshot after sweep", err)
	if string(raw) != "package active\n" {
		t.Fatalf("active bytes = %q, want %q", raw, "package active\n")
	}

	// Expired observed-to-exact upgrade renews liveness through sweep.
	upgradeRoot := Request{Roots: []Root{{Path: t.TempDir()}}}
	empty, _ := buildEntries(t, store, nil)
	roots := []publishedRoot{{root: upgradeRoot.Roots[0], manifest: empty}}
	observed, err := store.publish(ctx, upgradeRoot, roots, CaptureObserved, AdmissionScope)
	testutil.FailErr(t, "publish observed snapshot", err)
	_, err = store.db.ExecContext(ctx, `UPDATE source_snapshots SET created_ts = ? WHERE id = ?`, expiredTS, observed.ID)
	testutil.FailErr(t, "age observed snapshot", err)
	_, err = store.db.ExecContext(ctx, `UPDATE source_snapshot_heads SET published_ts = ? WHERE roots_key = ?`, expiredTS, observed.RootsKey)
	testutil.FailErr(t, "age observed head", err)
	_, err = store.publish(ctx, upgradeRoot, roots, CaptureExact, AdmissionScope)
	testutil.FailErr(t, "upgrade expired observed snapshot to exact", err)
	report2, _ := sweepCycle(t, store)
	if report2.SnapshotsDeleted != 0 {
		t.Fatalf("upgraded expired snapshot was reclaimed by sweep: %+v", report2)
	}
	upgraded, err := store.Get(ctx, observed.ID)
	testutil.FailErr(t, "read upgraded snapshot after sweep", err)
	if upgraded.Quality != CaptureExact {
		t.Fatalf("upgraded quality = %q, want %q", upgraded.Quality, CaptureExact)
	}
}
