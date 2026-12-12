package blueprint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFileStoreGetEnforcesReadRootConfinement(t *testing.T) {
	projectRoot := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.md")
	testutil.FailErr(t, "write outside markdown", os.WriteFile(outside, []byte("# Secret\n"), 0o600))

	bpDir := filepath.Join(projectRoot, filepath.FromSlash(BlueprintsDir()))
	testutil.FailErr(t, "mkdir blueprints dir", os.MkdirAll(bpDir, 0o755))
	realFile := filepath.Join(bpDir, "real.md")
	testutil.FailErr(t, "write real blueprint", os.WriteFile(realFile, []byte("---\ntitle: Real\n---\nBody\n"), 0o644))
	testutil.FailErr(t, "create in-root symlink", os.Symlink("real.md", filepath.Join(bpDir, "alias.md")))
	testutil.FailErr(t, "create outside symlink", os.Symlink(outside, filepath.Join(bpDir, "escape.md")))

	store := NewFileStore(func(_ context.Context, _ string) (string, error) { return projectRoot, nil })

	got, err := store.Get(t.Context(), "proj-1", BlueprintsDir()+"/alias.md")
	testutil.FailErr(t, "get within-root symlink blueprint", err)
	if got.Title != "Real" {
		t.Fatalf("Title = %q, want %q", got.Title, "Real")
	}

	_, err = store.Get(t.Context(), "proj-1", BlueprintsDir()+"/escape.md")
	if !errors.Is(err, fseffect.ErrSymlink) {
		t.Fatalf("Get(outside symlink) err = %v, want fseffect.ErrSymlink", err)
	}

	_, err = store.Get(t.Context(), "proj-1", BlueprintsDir()+"/missing.md")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(missing) err = %v, want ErrNotFound", err)
	}
}
