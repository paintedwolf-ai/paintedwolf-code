package consumer

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadMountedOrCoreConfinesSymlinksAndBoundsReads(t *testing.T) {
	mntRoot := t.TempDir()
	outsideDir := t.TempDir()

	outsideFile := filepath.Join(outsideDir, "secret.txt")
	testutil.FailErr(t, "write outside file", os.WriteFile(outsideFile, []byte("outside-secret"), 0o600))
	outsideSub := filepath.Join(outsideDir, "sub")
	testutil.FailErr(t, "mkdir outside sub", os.MkdirAll(outsideSub, 0o755))
	testutil.FailErr(t, "write outside sub file", os.WriteFile(filepath.Join(outsideSub, "nested.txt"), []byte("nested-secret"), 0o600))

	goodFile := filepath.Join(mntRoot, "good.txt")
	testutil.FailErr(t, "write good file", os.WriteFile(goodFile, []byte("hello"), 0o600))
	testutil.FailErr(t, "symlink file", os.Symlink(outsideFile, filepath.Join(mntRoot, "link.txt")))
	testutil.FailErr(t, "symlink dir", os.Symlink(outsideSub, filepath.Join(mntRoot, "escape")))
	largeFile := filepath.Join(mntRoot, "large.txt")
	testutil.FailErr(t, "write large file", os.WriteFile(largeFile, []byte(strings.Repeat("a", 64)), 0o600))

	eng := &Engine{
		viewID:       "test-view",
		rootsByID:    map[string]layeredfs.RootSpec{"r1": {ID: "r1", MountPath: mntRoot}},
		mountedPaths: map[string]string{"r1": mntRoot},
	}

	prevLimit := mountedEvidenceReadLimit
	mountedEvidenceReadLimit = 32
	t.Cleanup(func() { mountedEvidenceReadLimit = prevLimit })

	res, err := eng.ReadEvidence(t.Context(), layeredfs.QualifiedPath{RootID: "r1", Rel: "good.txt"})
	testutil.FailErr(t, "read regular mounted file", err)
	if string(res.Content) != "hello" {
		t.Fatalf("content = %q want %q", res.Content, "hello")
	}

	if _, err := eng.ReadEvidence(t.Context(), layeredfs.QualifiedPath{RootID: "r1", Rel: "link.txt"}); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("symlink file error = %v want fs.ErrInvalid", err)
	}

	if _, err := eng.ReadEvidence(t.Context(), layeredfs.QualifiedPath{RootID: "r1", Rel: "escape/nested.txt"}); err == nil {
		t.Fatal("symlinked parent directory escape succeeded")
	}

	if _, err := eng.ReadEvidence(t.Context(), layeredfs.QualifiedPath{RootID: "r1", Rel: "large.txt"}); !errors.Is(err, fs.ErrInvalid) {
		t.Fatalf("oversized file error = %v want fs.ErrInvalid", err)
	}
}
