package outputviews_test

import (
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
		Origin:         "reach",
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
