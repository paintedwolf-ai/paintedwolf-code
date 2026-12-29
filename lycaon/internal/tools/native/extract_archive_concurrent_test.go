package native

import (
	"archive/tar"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestExtractArchiveWithoutOverwriteSkipsConcurrentlyCreatedFile(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	body := []byte("from archive\n")
	testutil.FailErr(t, "tar header", tw.WriteHeader(&tar.Header{
		Name: "item.txt",
		Mode: 0o644,
		Size: int64(len(body)),
	}))
	_, err := tw.Write(body)
	testutil.FailErr(t, "tar write", err)
	testutil.FailErr(t, "tar close", tw.Close())

	archivePath := filepath.Join(dir, "bundle.tar")
	testutil.FailErr(t, "write archive", os.WriteFile(archivePath, buf.Bytes(), 0o644))
	destDir := filepath.Join(dir, "out")
	testutil.FailErr(t, "mkdir dest", os.MkdirAll(destDir, 0o755))

	tc := nativefixture.Context(dir)
	raced := false
	tc.Files.FileChangeReview = func(_ context.Context, _ []tools.FileChange) error {
		if !raced {
			raced = true
			return os.WriteFile(filepath.Join(destDir, "item.txt"), []byte("created concurrently\n"), 0o644)
		}
		return nil
	}
	tool := &ExtractArchiveTool{Boundary: nativefixture.Boundary(t)}
	res, err := tool.Extract(t.Context(), ExtractInput{
		Archive:   "bundle.tar",
		Dest:      "out",
		Overwrite: false,
	}, tc)
	testutil.FailErr(t, "extract archive", err)
	raw, err := os.ReadFile(filepath.Join(destDir, "item.txt"))
	testutil.FailErr(t, "read extracted path", err)
	if string(raw) != "created concurrently\n" {
		t.Fatalf("concurrently created file was overwritten: got %q, want %q", string(raw), "created concurrently\n")
	}
	if !slices.Contains(res.Skipped, "item.txt") {
		t.Fatalf("expected item.txt in Skipped, got %+v", res.Skipped)
	}
}
