package outputviews_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReachViewPublishVerifyAndTamperRepair(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, outputviews.DefaultMaxSessionOutputBytes)

	body := "state: complete\nmatches: files=2 sites=2\npkg/a.go:10 Compute\npkg/b.go:22 Compute\n"
	blobRel, sha := f.putRetainedBlob(t, body)

	view, err := mgr.Publish(t.Context(), outputviews.PublishRequest{
		SessionID:      f.sessionID,
		ProjectID:      f.projectID,
		OccurrenceKey:  "reach:SOURCE_WRITE_CALLS:scope-1:primary:1",
		ToolName:       "SOURCE_WRITE_CALLS",
		BlobRelPath:    blobRel,
		BlobSHA256:     sha,
		Representation: "text",
		Complete:       true,
		RetainedBytes:  int64(len(body)),
		OriginalBytes:  int64(len(body)),
		Origin:         outputviews.OriginReach,
		OutputDir:      f.outputDir,
	})
	testutil.FailErr(t, "publish reach view", err)

	if !strings.HasPrefix(view.OutputPath, "@output/reach/") || !strings.HasSuffix(view.OutputPath, ".txt") {
		t.Fatalf("unexpected reach OutputPath: %q", view.OutputPath)
	}
	diskPath := filepath.Join(f.outputDir, filepath.FromSlash(view.RelPath))
	got, err := os.ReadFile(diskPath)
	testutil.FailErr(t, "read materialized reach view", err)
	if string(got) != body {
		t.Fatalf("reach view content = %q, want %q", string(got), body)
	}

	// Delete the derived file and verify VerifyAndRepairView restores it atomically.
	testutil.FailErr(t, "remove derived reach view", os.Remove(diskPath))
	testutil.FailErr(t, "repair reach view", mgr.VerifyAndRepairView(t.Context(), f.sessionID, f.outputDir, view.RelPath))

	repaired, err := os.ReadFile(diskPath)
	testutil.FailErr(t, "read repaired reach view", err)
	if string(repaired) != body {
		t.Fatalf("repaired reach view content = %q, want %q", string(repaired), body)
	}

	// Cross-session access must be refused.
	if err := mgr.VerifyAndRepairView(t.Context(), "sess-other", f.outputDir, view.RelPath); err == nil {
		t.Fatal("expected cross-session reach view verification to fail")
	}

	// Directory substitution safety: replacing <host-id>.txt with a non-empty
	// directory must NOT recursively delete the directory or its contents.
	testutil.FailErr(t, "remove reach file before dir substitution", os.Remove(diskPath))
	testutil.FailErr(t, "substitute non-empty dir at reach path", os.MkdirAll(diskPath, 0o755))
	sentinel := filepath.Join(diskPath, "keep.txt")
	testutil.FailErr(t, "write sentinel inside substituted dir", os.WriteFile(sentinel, []byte("precious"), 0o644))

	if err := scratch.RemoveReachOutput(f.outputDir, view.HostID); err == nil {
		t.Fatal("RemoveReachOutput must refuse a substituted directory")
	}
	kept, err := os.ReadFile(sentinel)
	testutil.FailErr(t, "sentinel inside substituted dir must survive", err)
	if string(kept) != "precious" {
		t.Fatalf("sentinel content = %q, want precious", string(kept))
	}
}

func TestReachGenerationCustodyAndEviction(t *testing.T) {
	f := newFixture(t)
	mgr := outputviews.New(f.sqlDB, f.dataDir, 64)
	request := func(body string) outputviews.PublishRequest {
		rel, sha := f.putRetainedBlob(t, body)
		return outputviews.PublishRequest{SessionID: f.sessionID, ProjectID: f.projectID, Origin: outputviews.OriginReach,
			OccurrenceKey: "reach:occ", Representation: "text", Complete: true, OutputDir: f.outputDir,
			BlobRelPath: rel, BlobSHA256: sha, RetainedBytes: int64(len(body)), OriginalBytes: int64(len(body))}
	}
	initial := request("partial")
	v, err := mgr.Publish(t.Context(), initial)
	testutil.FailErr(t, "open reach", err)
	stable := filepath.Join(f.outputDir, v.RelPath)
	next := request("partial with rows")
	if _, err := mgr.Publish(t.Context(), next); !errors.Is(err, outputviews.ErrOccurrenceConflict) {
		t.Fatalf("immutable publication replaced generation: %v", err)
	}
	if _, err := mgr.AdvanceReach(t.Context(), v, request(strings.Repeat("x", 65))); !errors.Is(err, outputviews.ErrQuotaExceeded) {
		t.Fatalf("quota bypass: %v", err)
	}
	corrupt := next
	corrupt.BlobSHA256 = strings.Repeat("0", 64)
	if _, err := mgr.AdvanceReach(t.Context(), v, corrupt); err == nil {
		t.Fatal("accepted corrupt backing")
	}
	old, err := os.Open(stable)
	testutil.FailErr(t, "open original generation", err)
	defer func() { _ = old.Close() }()
	current, err := mgr.AdvanceReach(t.Context(), v, next)
	testutil.FailErr(t, "advance generation", err)
	if current.OutputPath != v.OutputPath || current.HostID != v.HostID {
		t.Fatal("pointer changed")
	}
	previous := make([]byte, len("partial"))
	if _, err := old.Read(previous); err != nil || string(previous) != "partial" {
		t.Fatalf("previous reader lost pinned generation: %q %v", previous, err)
	}
	final := request("complete")
	if _, err := mgr.AdvanceReach(t.Context(), v, final); !errors.Is(err, outputviews.ErrOccurrenceConflict) {
		t.Fatalf("stale publisher resumed: %v", err)
	}
	// Fail the atomic replacement after committing custody. Restart must
	// materialize the latest digest and never fall back to the old file.
	testutil.FailErr(t, "remove previous generation", os.Remove(stable))
	testutil.FailErr(t, "replace path by directory", os.Mkdir(stable, 0o700))
	if _, err := mgr.AdvanceReach(t.Context(), current, final); err == nil {
		t.Fatal("unexpected replacement of directory")
	}
	testutil.FailErr(t, "remove test directory", os.Remove(stable))
	restarted := outputviews.New(f.sqlDB, f.dataDir, 64)
	testutil.FailErr(t, "recover committed generation", restarted.RecoverPending(t.Context(), func(context.Context, string) (string, error) { return f.outputDir, nil }))
	body, err := os.ReadFile(stable)
	testutil.FailErr(t, "read recovered", err)
	if string(body) != "complete" {
		t.Fatalf("wrong digest after recovery: %q", body)
	}
	testutil.FailErr(t, "evict", restarted.EvictView(t.Context(), f.sessionID, v.HostID, f.outputDir))
	if _, err := mgr.AdvanceReach(t.Context(), current, final); err == nil {
		t.Fatal("late writer restored revoked binding")
	}
	if _, err := os.Stat(stable); !os.IsNotExist(err) {
		t.Fatalf("revoked reach remains: %v", err)
	}
}
