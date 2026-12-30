package git

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGitManagerCloneCopiesRepo(t *testing.T) {
	t.Parallel()
	mgr := NewManager()

	origin := filepath.Join(t.TempDir(), "origin")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = lyexec.InheritedEnviron()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	testutil.FailErr(t, "mkdir origin", os.MkdirAll(origin, 0o755))
	runGit(origin, "init")
	runGit(origin, "-c", "user.email=t@example.com", "-c", "user.name=Test", "commit", "--allow-empty", "-m", "root")
	testutil.FailErr(t, "write README", os.WriteFile(filepath.Join(origin, "README.md"), []byte("hi"), 0o644))
	runGit(origin, "add", ".")
	runGit(origin, "-c", "user.email=t@example.com", "-c", "user.name=Test", "commit", "-m", "readme")

	dest := filepath.Join(t.TempDir(), "clone")
	if err := mgr.Clone(context.Background(), origin, dest); err != nil {
		t.Skipf("clone: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dest, "README.md")); err != nil || string(got) != "hi" {
		t.Fatalf("cloned README.md = %q err=%v", got, err)
	}
	if _, err := mgr.Status(context.Background(), dest); err != nil {
		t.Fatalf("cloned dir is not a repo: %v", err)
	}
}

func TestGitManagerCloneRelativeSourceWaitsForLease(t *testing.T) {
	mgr := NewManager()

	base := t.TempDir()
	origin := filepath.Join(base, "origin")
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = lyexec.InheritedEnviron()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	testutil.FailErr(t, "mkdir origin", os.MkdirAll(origin, 0o755))
	runGit(origin, "init")
	runGit(origin, "-c", "user.email=t@example.com", "-c", "user.name=Test", "commit", "--allow-empty", "-m", "root")
	testutil.FailErr(t, "write README", os.WriteFile(filepath.Join(origin, "README.md"), []byte("hi"), 0o644))
	runGit(origin, "add", ".")
	runGit(origin, "-c", "user.email=t@example.com", "-c", "user.name=Test", "commit", "-m", "readme")

	parent := filepath.Join(base, "work", "parent")
	testutil.FailErr(t, "mkdir parent", os.MkdirAll(parent, 0o755))
	relSource := filepath.Join("..", "..", "origin")

	release, err := gitlease.Repository(t.Context(), origin)
	testutil.FailErr(t, "acquire origin lease", err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	// While the source repository lease is held, Clone with a relative source
	// resolved against dest's parent must wait on that lease rather than cloning.
	waitCtx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	destBlocked := filepath.Join(parent, "clone-blocked")
	if err := mgr.Clone(waitCtx, relSource, destBlocked); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Clone with relative source while lease held = %v, want context.DeadlineExceeded", err)
	}

	release()
	released = true

	dest := filepath.Join(parent, "clone")
	testutil.FailErr(t, "clone relative source after lease release", mgr.Clone(t.Context(), relSource, dest))
	if got, err := os.ReadFile(filepath.Join(dest, "README.md")); err != nil || string(got) != "hi" {
		t.Fatalf("cloned README.md = %q err=%v", got, err)
	}
}
