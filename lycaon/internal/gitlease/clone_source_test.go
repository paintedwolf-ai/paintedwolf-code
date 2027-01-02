package gitlease

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func seedRepoAt(t *testing.T, dir string) {
	t.Helper()
	testutil.FailErr(t, "mkdir repo", os.MkdirAll(dir, 0o755))
	gittest.Run(t, dir, "init", "-b", "main")
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600))
	gittest.CommitAll(t, dir, "one")
}

// A relative clone source through a symlinked directory (link/../origin)
// resolves through the symlink target as Git does, not lexically to runDir/origin.
func TestCloneSourceFollowsSymlinkBeforeDotDot(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval tempdir", err)

	realParent := filepath.Join(base, "real")
	realSub := filepath.Join(realParent, "sub")
	realOrigin := filepath.Join(realParent, "origin")
	seedRepoAt(t, realOrigin)
	testutil.FailErr(t, "mkdir real/sub", os.MkdirAll(realSub, 0o755))

	runDir := filepath.Join(base, "run")
	wrongOrigin := filepath.Join(runDir, "origin")
	seedRepoAt(t, wrongOrigin)
	testutil.FailErr(t, "symlink link -> real/sub", os.Symlink(realSub, filepath.Join(runDir, "link")))

	// filepath.Join would resolve the ".." before the link is followed.
	resolved, release, err := CloneSource(t.Context(), runDir, "link/../origin")
	testutil.FailErr(t, "clone source through symlink", err)
	defer release()

	if resolved != realOrigin {
		t.Fatalf("resolved = %q, want real target %q (not lexical %q)", resolved, realOrigin, wrongOrigin)
	}

	realKey, err := repositoryKey(t.Context(), realOrigin)
	testutil.FailErr(t, "real repo key", err)
	wrongKey, err := repositoryKey(t.Context(), wrongOrigin)
	testutil.FailErr(t, "wrong repo key", err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if dup, err := acquire(canceled, realKey); err == nil {
		if dup != nil {
			dup()
		}
		t.Fatal("real target repository was not leased")
	}
	wrongLease, err := acquire(t.Context(), wrongKey)
	testutil.FailErr(t, "lexical neighbor must remain unleased", err)
	wrongLease()
}

// A local folder whose name ends in a space must not be trimmed onto its neighbor.
func TestCloneSourcePreservesTrailingSpaceInLocalPath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval tempdir", err)

	neighbor := filepath.Join(base, "repo")
	spaced := filepath.Join(base, "repo ")
	seedRepoAt(t, neighbor)
	seedRepoAt(t, spaced)

	resolved, release, err := CloneSource(t.Context(), base, "repo ")
	testutil.FailErr(t, "clone source with trailing space", err)
	defer release()

	if resolved != spaced {
		t.Fatalf("resolved = %q, want %q (must not trim onto %q)", resolved, spaced, neighbor)
	}

	spacedKey, err := repositoryKey(t.Context(), spaced)
	testutil.FailErr(t, "spaced repo key", err)
	neighborKey, err := repositoryKey(t.Context(), neighbor)
	testutil.FailErr(t, "neighbor repo key", err)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if dup, err := acquire(canceled, spacedKey); err == nil {
		if dup != nil {
			dup()
		}
		t.Fatal("spaced repository was not leased")
	}
	neighborLease, err := acquire(t.Context(), neighborKey)
	testutil.FailErr(t, "neighbor repository must remain unleased", err)
	neighborLease()
}
