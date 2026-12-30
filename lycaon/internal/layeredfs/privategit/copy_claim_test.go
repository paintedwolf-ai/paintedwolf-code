package privategit_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func runGitInHook(ctx context.Context, dir string, args ...string) error {
	out, code, err := gitexec.Run(ctx, dir, args, gitexec.Opts{})
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git %s exited %d: %s", strings.Join(args, " "), code, strings.TrimSpace(string(out)))
	}
	return nil
}

func copySource(t *testing.T) string {
	t.Helper()
	source := t.TempDir()
	file := filepath.Join(source, "tracked")
	testutil.FailErr(t, "create file", os.WriteFile(file, []byte("base"), 0o600))
	gittest.InitCommit(t, source, "base")
	testutil.FailErr(t, "stage new bytes", os.WriteFile(file, []byte("next"), 0o600))
	gittest.Run(t, source, "add", "tracked")
	testutil.FailErr(t, "leave an edit", os.WriteFile(file, []byte("edit"), 0o600))
	return source
}

func claimCopy(t *testing.T, ctx context.Context, source string) (string, claim.WorkspaceStateSnapshot, error) {
	t.Helper()
	manager, err := privategit.NewManager(privategit.ManagerConfig{BackingDir: t.TempDir()})
	testutil.FailErr(t, "open retained store", err)
	coordinator := claim.NewCoordinator()
	req := claim.ClaimRequest{
		Identity:        claim.ClaimIdentity{ViewID: "copy", WorkerID: "worker", ProjectID: "project", SourceGeneration: 1},
		Storage:         claim.ClaimStorage{RuntimeDir: t.TempDir()},
		Grants:          []adapter.RootGrant{{RootID: "primary", Label: "project", SourcePath: source, IsPrimary: true}},
		Materialization: claim.ClaimMaterialization{GitObjectStore: manager.Store()},
		Hooks:           claim.ClaimHooks{PrivateGit: manager},
	}
	view, state, err := coordinator.ClaimSelectedView(ctx, req, adapter.NewEagerCopyAdapter(), adapter.ProbeResult{})
	if err != nil {
		if view != nil || state.Readiness != claim.StateFailedPreparation {
			t.Fatalf("failed claim published a view: %+v", state)
		}
		return "", state, err
	}
	t.Cleanup(func() {
		_, err := coordinator.ReleaseWorkerView(context.Background(), req.Identity.ViewID, nil)
		testutil.FailErr(t, "release claimed copy", err)
	})
	if state.Readiness != claim.StateReady {
		t.Fatalf("copy never became ready: %+v", state)
	}
	testutil.FailErr(t, "install copied repositories", adapter.BindCopiedGit(ctx, manager, view.Prepared, req.Identity.WorkerID, ""))
	return view.Prepared.PrimaryWorkPath, state, nil
}

func TestCopyClaimUsesPublishedFilesBesideGitLocks(t *testing.T) {
	for _, lock := range []string{"index.lock", "HEAD.lock", "config.lock", "packed-refs.lock", "refs/heads/pending.lock", "sharedindex." + strings.Repeat("a", 40) + ".lock"} {
		t.Run(lock, func(t *testing.T) {
			source := copySource(t)
			path := filepath.Join(source, ".git", lock)
			testutil.FailErr(t, "leave lock", os.WriteFile(path, []byte("unpublished"), 0o600))
			worker, _, err := claimCopy(t, t.Context(), source)
			testutil.FailErr(t, "claim beside a lock", err)
			if got := gittest.Run(t, worker, "status", "--porcelain"); got != "MM tracked\n" {
				t.Fatalf("worker status %q", got)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != "unpublished" {
				t.Fatalf("source lock changed: %q (%v)", data, err)
			}
			if _, err := os.Lstat(filepath.Join(worker, ".git", lock)); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("copied unpublished lock: %v", err)
			}
		})
	}
}

func TestCopyClaimIdentifiesUnreadableIndex(t *testing.T) {
	source := copySource(t)
	index := filepath.Join(source, ".git", "index")
	testutil.FailErr(t, "deny index read", os.Chmod(index, 0))
	if f, err := os.Open(index); err == nil {
		_ = f.Close()
		// A privileged process can read mode 000. A folder is never an index.
		testutil.FailErr(t, "remove readable index", os.Remove(index))
		testutil.FailErr(t, "replace index with directory", os.Mkdir(index, 0o700))
	} else if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("deny read: %v", err)
	}
	_, state, err := claimCopy(t, t.Context(), source)
	var path *fs.PathError
	if !errors.As(err, &path) || filepath.Base(path.Path) != "index" {
		t.Fatalf("expected the index error, got %v", err)
	}
	if state.Notice.ReasonCode != adapter.ReasonGitSeedFailed || state.Notice.Diagnostic != err.Error() {
		t.Fatalf("wrong claim notice for unreadable index: %+v", state.Notice)
	}
}

func TestCopyClaimKeepsTheOpenedSplitIndex(t *testing.T) {
	for _, boundary := range []string{"before open", "after open", "before shared files"} {
		t.Run(boundary, func(t *testing.T) {
			source := copySource(t)
			index := filepath.Join(source, ".git", "index")
			save := t.TempDir()
			old, replacement := filepath.Join(save, "old"), filepath.Join(save, "replacement")
			git := func(args ...string) string { return gittest.Run(t, source, args...) }
			git("update-index", "--split-index")
			before := git("ls-files", "--stage")
			if strings.TrimSpace(git("rev-parse", "--shared-index-path")) == "" {
				t.Fatal("original index is not split")
			}
			testutil.FailErr(t, "hold original index", os.Rename(index, old))
			git("add", "tracked")
			git("update-index", "--split-index")
			after := git("ls-files", "--stage")
			if before == after {
				t.Fatal("expected two different staged versions")
			}
			testutil.FailErr(t, "hold replacement", os.Rename(index, replacement))
			testutil.FailErr(t, "publish original", os.Rename(old, index))
			replace := func() error { return os.Rename(replacement, index) }
			want, status := before, "MM tracked\n"
			var opening, opened, read func() error
			switch boundary {
			case "before open":
				opening = replace
				want, status = after, "M  tracked\n"
			case "after open":
				opened = replace
			case "before shared files":
				read = replace
			}
			ctx := privategit.WithIndexCaptureHooks(t.Context(), opening, opened, read)
			worker, _, err := claimCopy(t, ctx, source)
			testutil.FailErr(t, "copy across replacement", err)
			if got := git("ls-files", "--stage"); got != after {
				t.Fatalf("source staged state %q, want replacement %q", got, after)
			}
			if got := gittest.Run(t, worker, "ls-files", "--stage"); got != want {
				t.Fatalf("copy staged state %q, want opened index %q", got, want)
			}
			if got := gittest.Run(t, worker, "status", "--porcelain"); got != status {
				t.Fatalf("worker status across replacement %q", got)
			}
		})
	}
}

func TestCopyClaimRejectsShortIndexRead(t *testing.T) {
	source := copySource(t)
	ctx := privategit.WithIndexCaptureHooks(t.Context(), nil, func() error {
		return os.Truncate(filepath.Join(source, ".git", "index"), 1)
	}, nil)
	_, state, err := claimCopy(t, ctx, source)
	if !errors.Is(err, io.ErrUnexpectedEOF) || state.Notice.ReasonCode != adapter.ReasonGitSeedFailed {
		t.Fatalf("short read returned %v, notice %+v", err, state.Notice)
	}
}

func TestCopyClaimRefusesAnIndexLinkAtOpen(t *testing.T) {
	source := copySource(t)
	index := filepath.Join(source, ".git", "index")
	ctx := privategit.WithIndexCaptureHooks(t.Context(), func() error {
		if err := os.Rename(index, index+".real"); err != nil {
			return err
		}
		return os.Symlink("index.real", index)
	}, nil, nil)
	_, state, err := claimCopy(t, ctx, source)
	if !errors.Is(err, privategit.ErrUnauthorizedGitTarget) || state.Notice.ReasonCode != adapter.ReasonGitSeedFailed {
		t.Fatalf("index link returned %v, notice %+v", err, state.Notice)
	}
}

func TestCopyClaimPreservesRefsAcrossPackRefs(t *testing.T) {
	for _, tc := range []struct {
		name             string
		priorPackedRefs  bool
		packAtRefOpening bool
	}{
		{name: "between_loose_and_packed_without_prior_packed_refs"},
		{name: "between_loose_and_packed_with_prior_packed_refs", priorPackedRefs: true},
		{name: "between_listing_and_reading_loose_ref", packAtRefOpening: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := copySource(t)
			git := func(dir string, args ...string) string {
				t.Helper()
				return gittest.Run(t, dir, args...)
			}
			if tc.priorPackedRefs {
				git(source, "branch", "earlier")
				git(source, "pack-refs", "--all")
			}
			git(source, "checkout", "-b", "feature/packed")
			testutil.FailErr(t, "add branch commit file", os.WriteFile(filepath.Join(source, "branch.txt"), []byte("branch\n"), 0o600))
			git(source, "add", "branch.txt")
			git(source, "commit", "-m", "branch commit")

			packed := false
			packOnce := func() error {
				if packed {
					return nil
				}
				packed = true
				return runGitInHook(t.Context(), source, "pack-refs", "--all")
			}
			var ctx context.Context
			if tc.packAtRefOpening {
				ctx = privategit.WithRefCaptureHooks(t.Context(), packOnce, nil)
			} else {
				ctx = privategit.WithRefCaptureHooks(t.Context(), nil, packOnce)
			}
			worker, _, err := claimCopy(t, ctx, source)
			testutil.FailErr(t, "copy across pack-refs", err)
			if !packed {
				t.Fatal("pack-refs hook did not run")
			}
			wantHead := strings.TrimSpace(git(source, "rev-parse", "HEAD"))
			gotHead := strings.TrimSpace(git(worker, "rev-parse", "HEAD"))
			if gotHead != wantHead {
				t.Fatalf("worker HEAD = %q, want %q", gotHead, wantHead)
			}
			wantRefs := git(source, "for-each-ref", "--format=%(refname) %(objectname)")
			gotRefs := git(worker, "for-each-ref", "--format=%(refname) %(objectname)")
			if gotRefs != wantRefs {
				t.Fatalf("worker refs mismatch:\ngot:\n%s\nwant:\n%s", gotRefs, wantRefs)
			}
		})
	}
}

func TestCopyClaimContinuesWhenRefSubfolderDisappears(t *testing.T) {
	source := copySource(t)
	git := func(dir string, args ...string) string {
		t.Helper()
		return gittest.Run(t, dir, args...)
	}
	git(source, "branch", "aaa/disappearing")
	git(source, "branch", "zzz-unpacked")
	wantCommit := strings.TrimSpace(git(source, "rev-parse", "refs/heads/zzz-unpacked"))

	removed := false
	ctx := privategit.WithRefDirOpeningHook(t.Context(), func(rel string) error {
		if filepath.ToSlash(rel) != "refs/heads/aaa" {
			return nil
		}
		removed = true
		return runGitInHook(t.Context(), source, "branch", "-D", "aaa/disappearing")
	})
	worker, _, err := claimCopy(t, ctx, source)
	testutil.FailErr(t, "copy when ref subfolder disappears", err)
	if !removed {
		t.Fatal("ref subfolder hook did not run")
	}
	gotCommit := strings.TrimSpace(git(worker, "rev-parse", "refs/heads/zzz-unpacked"))
	if gotCommit != wantCommit {
		t.Fatalf("unpacked branch zzz-unpacked = %q, want %q", gotCommit, wantCommit)
	}
}

func TestCopyClaimKeepsHeadWithItsBranch(t *testing.T) {
	for _, scenario := range []string{"switch", "rename", "unborn", "fetch", "unstable"} {
		t.Run(scenario, func(t *testing.T) {
			source := t.TempDir()
			testutil.FailErr(t, "seed tracked file", os.WriteFile(filepath.Join(source, "tracked"), []byte("base\n"), 0644))
			gittest.InitCommit(t, source, "base")
			oid := strings.TrimSpace(gittest.Run(t, source, "rev-parse", "HEAD"))
			branch := strings.TrimSpace(gittest.Run(t, source, "symbolic-ref", "HEAD"))
			if scenario == "unborn" {
				branch = "refs/heads/unborn"
				gittest.Run(t, source, "symbolic-ref", "HEAD", branch)
			}
			reads := 0
			opening := func() error {
				reads++
				switch scenario {
				case "unstable":
					return runGitInHook(t.Context(), source, "branch", "-m", fmt.Sprintf("moved-%d", reads))
				case "fetch":
					return runGitInHook(t.Context(), source, "update-ref", fmt.Sprintf("refs/remotes/origin/fetched-%d", reads), oid)
				}
				if reads > 1 {
					return nil
				}
				switch scenario {
				case "switch":
					return runGitInHook(t.Context(), source, "checkout", "-b", "another")
				case "rename":
					return runGitInHook(t.Context(), source, "branch", "-m", "renamed")
				}
				return nil
			}
			ctx := privategit.WithRefCaptureHooks(t.Context(), opening, nil)
			worker, _, err := claimCopy(t, ctx, source)
			if reads == 0 {
				t.Fatal("did not read a branch")
			}
			if scenario == "unstable" {
				if !errors.Is(err, layeredfs.ErrGitPending) {
					t.Fatalf("unstable branch: %v", err)
				}
				return
			}
			testutil.FailErr(t, "copy", err)
			if scenario == "rename" {
				branch = "refs/heads/renamed"
			}
			if got := strings.TrimSpace(gittest.Run(t, worker, "symbolic-ref", "HEAD")); got != branch {
				t.Fatalf("branch %q, want %q", got, branch)
			}
			if scenario == "unborn" {
				if got := gittest.Run(t, worker, "for-each-ref", "--format=%(refname)", branch); strings.TrimSpace(got) != "" {
					t.Fatalf("unexpected branch: %s", got)
				}
				return
			}
			if got := strings.TrimSpace(gittest.Run(t, worker, "rev-parse", "HEAD")); got != oid {
				t.Fatalf("commit %q, want %q", got, oid)
			}
			if status := gittest.Run(t, worker, "status", "--porcelain"); strings.TrimSpace(status) != "" {
				t.Fatalf("dirty copied checkout: %s", status)
			}
		})
	}
}
