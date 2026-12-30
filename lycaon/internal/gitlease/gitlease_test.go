package gitlease

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	os.Exit(m.Run())
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-b", "main")
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0o600))
	gittest.CommitAll(t, dir, "one")
	return dir
}

// A clone or ls-remote against a local repository is a live read of refs and
// packs this host may be rewriting, so it takes the same key as the mutating
// side. The test compares keys rather than racing two calls.
func TestCloneSourceTakesTheSameLeaseAsMutatingTheSourceRepository(t *testing.T) {
	src := initRepo(t)
	key, err := repositoryKey(t.Context(), src)
	testutil.FailErr(t, "resolve repository key", err)

	release, err := func() (func(), error) {
		_, rel, err := CloneSource(t.Context(), "", "file://"+src)
		return rel, err
	}()
	testutil.FailErr(t, "lease clone source", err)
	defer release()

	// Held, so the token channel is empty and a canceled context is the only
	// ready case in the select — no timing, no flake.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	second, err := acquire(ctx, key)
	if second != nil {
		second()
	}
	if err == nil {
		t.Fatal("mutating the source repository proceeded while a clone held its lease")
	}
}

func TestCloneSourceResolvesRelativeSourceAgainstRunDir(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "origin-repo")
	testutil.FailErr(t, "mkdir origin-repo", os.MkdirAll(src, 0o755))
	gittest.Run(t, src, "init", "-b", "main")
	testutil.FailErr(t, "write", os.WriteFile(filepath.Join(src, "a.txt"), []byte("a"), 0o600))
	gittest.CommitAll(t, src, "one")

	runDir := filepath.Join(base, "work", "parent")
	testutil.FailErr(t, "mkdir runDir", os.MkdirAll(runDir, 0o755))
	relSource := filepath.Join("..", "..", "origin-repo")

	resolvedRel, releaseRel, err := CloneSource(t.Context(), runDir, relSource)
	testutil.FailErr(t, "lease relative clone source", err)
	defer releaseRel()

	wantAbs, err := filepath.Abs(src)
	testutil.FailErr(t, "abs src", err)
	if resolvedRel != wantAbs {
		t.Fatalf("resolved relative source = %q, want %q", resolvedRel, wantAbs)
	}

	// Resolve the repository key with a live context first, then probe acquire
	// with a canceled context so failure proves the lease is held (not that
	// repositoryKey saw a canceled context).
	keyAbs, err := repositoryKey(t.Context(), wantAbs)
	testutil.FailErr(t, "resolve repository key for absolute path", err)
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if second, err := acquire(canceledCtx, keyAbs); err == nil {
		if second != nil {
			second()
		}
		t.Fatal("absolute path acquired lease while relative path held it")
	}
	releaseRel()

	resolvedAbs, releaseAbs, err := CloneSource(t.Context(), runDir, wantAbs)
	testutil.FailErr(t, "lease absolute clone source", err)
	defer releaseAbs()
	if resolvedAbs != wantAbs {
		t.Fatalf("resolved absolute source = %q, want %q", resolvedAbs, wantAbs)
	}
	keyRel, err := repositoryKey(t.Context(), resolvedRel)
	testutil.FailErr(t, "resolve repository key for relative path", err)
	if second, err := acquire(canceledCtx, keyRel); err == nil {
		if second != nil {
			second()
		}
		t.Fatal("relative path acquired lease while absolute path held it")
	}
}

func TestCloneSourceLeavesRemoteSourcesUnleased(t *testing.T) {
	for _, source := range []string{
		"https://example.invalid/pack.git",
		"git@example.invalid:owner/pack.git",
		"ssh://example.invalid/pack.git",
	} {
		resolved, release, err := CloneSource(t.Context(), t.TempDir(), source)
		testutil.FailErr(t, "lease remote source "+source, err)
		if resolved != source {
			t.Fatalf("remote source = %q, want unchanged %q", resolved, source)
		}
		release()
	}
	leases.Lock()
	held := len(leases.byKey)
	leases.Unlock()
	if held != 0 {
		t.Fatalf("remote sources left %d lease keys behind", held)
	}
}

// Cancellation is an error even when the source does not require a repository lease.
func TestCloneSourceSeparatesANonRepositoryFromACanceledCaller(t *testing.T) {
	plain := t.TempDir()
	_, release, err := CloneSource(t.Context(), "", plain)
	testutil.FailErr(t, "lease non-repository source", err)
	release()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := CloneSource(ctx, "", initRepo(t)); err == nil {
		t.Fatal("canceled clone-source lease reported success")
	}
}

// One repository, one lease, whichever door the caller came through.
func TestRepositoryAndPathLeasesReleaseTheirKeys(t *testing.T) {
	dir := initRepo(t)
	release, err := Repository(t.Context(), dir)
	testutil.FailErr(t, "repository lease", err)
	pathRelease, err := Path(t.Context(), filepath.Join(dir, "staging"))
	testutil.FailErr(t, "path lease", err)

	release()
	release() // idempotent: a deferred release after an explicit one is normal
	pathRelease()

	leases.Lock()
	held := len(leases.byKey)
	leases.Unlock()
	if held != 0 {
		t.Fatalf("released leases left %d keys behind", held)
	}
}

func TestCheckoutsWithTheSameStorageTakeTheSameLease(t *testing.T) {
	source, dir := initRepo(t), filepath.Join(t.TempDir(), "workdir")
	gittest.NewWorkdir(t, source, dir)
	want, err := repositoryKey(t.Context(), source)
	testutil.FailErr(t, "resolve source key", err)
	got, err := repositoryKey(t.Context(), dir)
	testutil.FailErr(t, "resolve checkout key", err)
	if got != want {
		t.Fatalf("lease = %q, want %q", got, want)
	}
}
