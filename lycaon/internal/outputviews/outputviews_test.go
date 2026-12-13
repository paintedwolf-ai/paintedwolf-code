package outputviews_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/bytebound"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

type outputViewFixture struct {
	dataDir   string
	dbPath    string
	sqlDB     *db.Store
	sessions  *store.Repositories
	folders   *scratch.Folders
	projectID string
	sessionID string
	outputDir string
	scratch   string
}

func newFixture(t *testing.T) *outputViewFixture {
	t.Helper()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "store.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	projectID := testdbseed.DefaultProjectID
	testdbseed.InsertProjectRoot(t, sqlDB, projectID, dataDir)
	sqlStore := store.NewSQL(sqlDB)
	sess, err := sqlStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: projectID,
	}, projectID)
	testutil.FailErr(t, "create session", err)
	folders := scratch.New(dataDir)
	dirs, err := folders.Ensure(sess.ID)
	testutil.FailErr(t, "ensure session dirs", err)
	return &outputViewFixture{
		dataDir:   dataDir,
		dbPath:    dbPath,
		sqlDB:     sqlDB,
		sessions:  sqlStore,
		folders:   folders,
		projectID: projectID,
		sessionID: sess.ID,
		outputDir: dirs.Output,
		scratch:   dirs.Scratch,
	}
}

func (f *outputViewFixture) putRetainedBlob(t *testing.T, payload string) (relPath, sha string) {
	t.Helper()
	hostDir, err := project.EnsureHostDataDir(f.dataDir, f.projectID)
	testutil.FailErr(t, "ensure host data dir", err)
	relPath = tooloutput.ToolOutputSpillRelPath(payload)
	bs := blobstore.Store{Root: hostDir}
	_, err = bs.PutAt(t.Context(), relPath, strings.NewReader(payload), bytebound.Materialization(64<<20))
	testutil.FailErr(t, "put retained blob", err)
	sum := sha256.Sum256([]byte(payload))
	return relPath, hex.EncodeToString(sum[:])
}

func TestPublishIdempotentCollisionFreeAndPersistedAcrossRestart(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)

	jsonBody := "{\n  \"items\": [1, 2, 3]\n}"
	blobRel, blobSHA := f.putRetainedBlob(t, jsonBody)

	req := outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "inv-1",
		ToolName:       "find",
		ToolCallID:     "../provider/call:weird",
		BlobRelPath:    blobRel,
		BlobSHA256:     blobSHA,
		Representation: "json",
		Complete:       true,
		RetainedBytes:  int64(len(jsonBody)),
		OriginalBytes:  int64(len(jsonBody)),
		Origin:         "tool_result",
		OutputDir:      f.outputDir,
	}
	v1, err := mgr.Publish(t.Context(), req)
	testutil.FailErr(t, "publish json view", err)
	if !strings.HasPrefix(v1.OutputPath, "@output/results/") || !strings.HasSuffix(v1.OutputPath, "/body.json") {
		t.Fatalf("unexpected json output path %q", v1.OutputPath)
	}
	if strings.Contains(v1.OutputPath, "provider") || strings.Contains(v1.OutputPath, "..") {
		t.Fatalf("output path leaked provider call id spelling: %q", v1.OutputPath)
	}

	// Verify read-only mode and exact byte digest.
	abs := filepath.Join(f.outputDir, filepath.FromSlash(v1.RelPath))
	info, err := os.Lstat(abs)
	testutil.FailErr(t, "lstat published view", err)
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("mode = %o want 0444", info.Mode().Perm())
	}
	gotBytes, err := os.ReadFile(abs)
	testutil.FailErr(t, "read published view", err)
	if string(gotBytes) != jsonBody {
		t.Fatalf("derived view bytes mismatch: got %q want %q", string(gotBytes), jsonBody)
	}

	// Repeated publication for the same occurrence is idempotent.
	v1Repeat, err := mgr.Publish(t.Context(), req)
	testutil.FailErr(t, "idempotent repeat publish", err)
	if v1Repeat.HostID != v1.HostID || v1Repeat.OutputPath != v1.OutputPath {
		t.Fatalf("repeat publish changed identity: %+v vs %+v", v1Repeat, v1)
	}

	// Changing representation, project, original_bytes, or origin for the same occurrence is refused.
	for name, mutate := range map[string]func(*outputviews.PublishRequest){
		"representation": func(r *outputviews.PublishRequest) { r.Representation = "text" },
		"project":        func(r *outputviews.PublishRequest) { r.ProjectID = "other-project" },
		"original_bytes": func(r *outputviews.PublishRequest) { r.OriginalBytes = req.OriginalBytes + 1 },
		"origin":         func(r *outputviews.PublishRequest) { r.Origin = "overlay_promote" },
	} {
		conflictReq := req
		mutate(&conflictReq)
		if _, err := mgr.Publish(t.Context(), conflictReq); !errors.Is(err, outputviews.ErrOccurrenceConflict) {
			t.Fatalf("%s conflict: expected ErrOccurrenceConflict, got %v", name, err)
		}
	}

	// A second occurrence with the same provider call-ID spelling gets a distinct path.
	req2 := req
	req2.OccurrenceKey = "inv-2"
	v2, err := mgr.Publish(t.Context(), req2)
	testutil.FailErr(t, "publish second occurrence", err)
	if v2.HostID == v1.HostID || v2.OutputPath == v1.OutputPath {
		t.Fatalf("second occurrence claimed earlier path: %q", v2.OutputPath)
	}

	// Simulate process restart: delete derived file, open fresh manager on same DB.
	testutil.FailErr(t, "delete derived view", os.Remove(abs))
	restarted := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
	testutil.FailErr(t, "ensure views after restart", restarted.EnsureSessionViews(t.Context(), f.sessionID, f.outputDir))

	restoredBytes, err := os.ReadFile(abs)
	testutil.FailErr(t, "read restored view", err)
	if string(restoredBytes) != jsonBody {
		t.Fatalf("restored bytes mismatch after restart")
	}

	// Tamper with derived file (same length overwrite) and verify repair via native check.
	testutil.FailErr(t, "chmod for tamper", os.Chmod(abs, 0o600))
	tampered := strings.Repeat("!", len(jsonBody))
	testutil.FailErr(t, "tamper derived view", os.WriteFile(abs, []byte(tampered), 0o444))
	testutil.FailErr(t, "repair tampered view", restarted.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, v1.RelPath))
	repairedBytes, err := os.ReadFile(abs)
	testutil.FailErr(t, "read repaired view", err)
	if string(repairedBytes) != jsonBody {
		t.Fatalf("tampered view was not repaired: got %q", string(repairedBytes))
	}

	// Pinning: CountMessageSpillRefsByPath must include session_output_views.
	queries := db.New(f.sqlDB)
	count, err := queries.CountMessageSpillRefsByPath(t.Context(), db.CountMessageSpillRefsByPathParams{
		TargetProjectID: f.projectID,
		TargetRelPath:   blobRel,
	})
	testutil.FailErr(t, "count pinned spill refs", err)
	if count < 2 {
		t.Fatalf("expected pinned spill ref count >= 2, got %d", count)
	}
}

func TestQuotaFailureMissingBlobCrossSessionAndConcurrentReads(t *testing.T) {
	f := newFixture(t)
	body := strings.Repeat("line-of-text\n", 64)
	blobRel, blobSHA := f.putRetainedBlob(t, body)

	// Quota exceeded refuses without exposing a dangling path.
	tightMgr := outputviews.New(f.sqlDB, f.dataDir, int64(len(body)-1))
	_, err := tightMgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "quota-fail",
		BlobRelPath:    blobRel,
		BlobSHA256:     blobSHA,
		Representation: "text",
		Complete:       true,
		RetainedBytes:  int64(len(body)),
		OriginalBytes:  int64(len(body)),
		Origin:         "tool_result",
		OutputDir:      f.outputDir,
	})
	if !errors.Is(err, outputviews.ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded, got %v", err)
	}

	// Normal publish succeeds.
	mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "ok-1",
		BlobRelPath:    blobRel,
		BlobSHA256:     blobSHA,
		Representation: "text",
		Complete:       false,
		RetainedBytes:  int64(len(body)),
		OriginalBytes:  int64(len(body) + 500),
		Origin:         "tool_result",
		OutputDir:      f.outputDir,
	})
	testutil.FailErr(t, "publish capped text view", err)
	if !strings.HasSuffix(view.OutputPath, "/body.txt") || view.Complete {
		t.Fatalf("capped view must be incomplete .txt: %+v", view)
	}

	// Cross-session attempt is refused.
	otherSess, err := f.sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:   api.SessionPostureBuild,
		ProjectID: f.projectID,
	}, f.projectID)
	testutil.FailErr(t, "create other session", err)
	otherDirs, err := f.folders.Ensure(otherSess.ID)
	testutil.FailErr(t, "ensure other session dirs", err)
	if err := mgr.VerifyAndRepairView(t.Context(), otherSess.ID, otherDirs.Output, view.RelPath); !errors.Is(err, outputviews.ErrOutputViewNotFound) {
		t.Fatalf("cross-session verify expected ErrOutputViewNotFound, got %v", err)
	}

	// Concurrent repairs after deleting derived file all succeed cleanly.
	abs := filepath.Join(f.outputDir, filepath.FromSlash(view.RelPath))
	testutil.FailErr(t, "remove derived before concurrent repair", os.Remove(abs))
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, view.RelPath)
		}()
	}
	wg.Wait()
	close(errs)
	for cerr := range errs {
		testutil.FailErr(t, "concurrent repair", cerr)
	}

	// Missing backing blob removes tampered derived file and returns ErrOutputViewUnavailable.
	blobAbs := tooloutput.DiskPath(project.HostDataDir(f.dataDir, f.projectID), blobRel)
	testutil.FailErr(t, "delete backing blob", os.Remove(blobAbs))
	testutil.FailErr(t, "chmod derived", os.Chmod(abs, 0o600))
	testutil.FailErr(t, "corrupt derived", os.WriteFile(abs, []byte("corrupt"), 0o444))
	if err := mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, view.RelPath); !errors.Is(err, outputviews.ErrOutputViewUnavailable) {
		t.Fatalf("missing blob expected ErrOutputViewUnavailable, got %v", err)
	}
	if _, statErr := os.Lstat(abs); !os.IsNotExist(statErr) {
		t.Fatalf("tampered derived file survived missing-blob failure: %v", statErr)
	}

	// Eviction clears derived files and DB binding.
	testutil.FailErr(t, "evict view", mgr.EvictView(t.Context(), f.sessionID, view.HostID, f.outputDir))
	if err := mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, view.RelPath); !errors.Is(err, outputviews.ErrOutputViewNotFound) {
		t.Fatalf("evicted view expected ErrOutputViewNotFound, got %v", err)
	}
}

func TestRecoverPendingMaterializesUnmaterializedViewsAtStartup(t *testing.T) {
	f := newFixture(t)
	body := "pending-recovery-payload\n"
	blobRel, blobSHA := f.putRetainedBlob(t, body)

	mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "pending-1",
		BlobRelPath:    blobRel,
		BlobSHA256:     blobSHA,
		Representation: "text",
		Complete:       true,
		RetainedBytes:  int64(len(body)),
		OriginalBytes:  int64(len(body)),
		Origin:         "tool_result",
		OutputDir:      f.outputDir,
	})
	testutil.FailErr(t, "publish view", err)

	// Simulate crash between DB commit and materialization.
	abs := filepath.Join(f.outputDir, filepath.FromSlash(view.RelPath))
	testutil.FailErr(t, "remove derived file", os.Remove(abs))
	_, err = f.sqlDB.ExecContext(t.Context(), `UPDATE session_output_views SET materialized = 0 WHERE host_id = ?`, view.HostID)
	testutil.FailErr(t, "reset materialized flag", err)

	restarted := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
	testutil.FailErr(t, "recover pending views", restarted.RecoverPending(t.Context(), func(_ context.Context, sid string) (string, error) {
		if sid != f.sessionID {
			return "", errors.New("unexpected session")
		}
		return f.outputDir, nil
	}))
	got, err := os.ReadFile(abs)
	testutil.FailErr(t, "read recovered file", err)
	if string(got) != body {
		t.Fatalf("recovered bytes = %q want %q", string(got), body)
	}
}

func TestPublishFailureRetryAndConcurrentRepeatLeaveNoOrphan(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)
	body := "retry-after-missing-blob\n"
	sum := sha256.Sum256([]byte(body))
	blobRel := tooloutput.ToolOutputSpillRelPath(body)
	req := outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "occ-retry",
		ToolName:       "read",
		ToolCallID:     "call-retry",
		BlobRelPath:    blobRel,
		BlobSHA256:     hex.EncodeToString(sum[:]),
		Representation: "text",
		Complete:       true,
		RetainedBytes:  int64(len(body)),
		OriginalBytes:  int64(len(body)),
		Origin:         "tool_result",
		OutputDir:      f.outputDir,
	}

	// Concurrent publishes while backing blob is absent must all fail cleanly
	// and leave zero DB bindings and zero orphan derived files.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := mgr.Publish(t.Context(), req)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, outputviews.ErrOutputViewUnavailable) {
			t.Fatalf("expected ErrOutputViewUnavailable while blob absent, got %v", err)
		}
	}
	var rows int
	testutil.FailErr(t, "count bindings after failed publish", f.sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM session_output_views WHERE session_id = ? AND occurrence_key = ?`, f.sessionID, req.OccurrenceKey).Scan(&rows))
	if rows != 0 {
		t.Fatalf("failed publish left %d dangling bindings", rows)
	}
	entries, err := os.ReadDir(filepath.Join(f.outputDir, scratch.ResultOutputsSubdir))
	if err == nil && len(entries) != 0 {
		t.Fatalf("failed publish left orphan directories: %v", entries)
	}

	// Once the backing blob is present, concurrent retries succeed idempotently
	// with a single durable binding and identical host_id.
	f.putRetainedBlob(t, body)
	views := make(chan outputviews.View, 4)
	retryErrs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, err := mgr.Publish(t.Context(), req)
			if err != nil {
				retryErrs <- err
				return
			}
			views <- v
		}()
	}
	wg.Wait()
	close(views)
	close(retryErrs)
	for err := range retryErrs {
		testutil.FailErr(t, "concurrent retry publish", err)
	}
	var first outputviews.View
	for v := range views {
		if first.HostID == "" {
			first = v
		} else if v.HostID != first.HostID || v.OutputPath != first.OutputPath {
			t.Fatalf("concurrent retries diverged: %+v vs %+v", v, first)
		}
	}
	testutil.FailErr(t, "count bindings after retry", f.sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM session_output_views WHERE session_id = ? AND occurrence_key = ? AND materialized = 1`, f.sessionID, req.OccurrenceKey).Scan(&rows))
	if rows != 1 {
		t.Fatalf("expected 1 materialized binding, got %d", rows)
	}

	// Session deletion cascades session_output_views, releasing blob pins, and
	// scratch.Folders.Remove clears derived files on disk.
	testutil.FailErr(t, "delete session", f.sessions.Sessions.Delete(t.Context(), f.sessionID))
	testutil.FailErr(t, "remove session folders", f.folders.Remove(f.sessionID))
	mgr.ForgetSession(f.sessionID)
	testutil.FailErr(t, "count bindings after session delete", f.sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM session_output_views WHERE session_id = ?`, f.sessionID).Scan(&rows))
	if rows != 0 {
		t.Fatalf("session deletion left %d view bindings", rows)
	}
	count, err := db.New(f.sqlDB).CountMessageSpillRefsByPath(t.Context(), db.CountMessageSpillRefsByPathParams{
		TargetProjectID: f.projectID,
		TargetRelPath:   blobRel,
	})
	testutil.FailErr(t, "count spill refs after session delete", err)
	if count != 0 {
		t.Fatalf("expected 0 spill refs after session delete, got %d", count)
	}
	if _, statErr := os.Stat(f.outputDir); !os.IsNotExist(statErr) {
		t.Fatalf("output dir survived session deletion: %v", statErr)
	}
}
