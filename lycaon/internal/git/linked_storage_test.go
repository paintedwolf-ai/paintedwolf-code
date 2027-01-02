//go:build integration

package git

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Every kind of checkout that Git makes takes every operation. One in which only a
// part of the storage is a link can still be looked at, and the refusal names the link.
func TestOperationsInEveryKindOfCheckout(t *testing.T) {
	t.Parallel()
	link := func(t *testing.T, target, name string) {
		t.Helper()
		testutil.FailErr(t, "remove what is linked", os.RemoveAll(name))
		testutil.FailErr(t, "link", os.Symlink(target, name))
	}
	kinds := []struct {
		name     string
		leadsOut string
		checkout func(t *testing.T, source string) string
	}{
		{name: "plain", checkout: func(_ *testing.T, source string) string { return source }},
		{name: "linked worktree", checkout: func(t *testing.T, source string) string {
			gittest.Run(t, source, "checkout", "--detach")
			dir := filepath.Join(t.TempDir(), "worktree")
			gittest.Run(t, source, "worktree", "add", dir, "main")
			return dir
		}},
		{name: "linked storage", checkout: func(t *testing.T, source string) string {
			dir := filepath.Join(t.TempDir(), "workdir")
			gittest.NewWorkdir(t, source, dir)
			return dir
		}},
		{name: "worktree of linked storage", checkout: func(t *testing.T, source string) string {
			dir := filepath.Join(t.TempDir(), "workdir")
			gittest.NewWorkdir(t, source, dir)
			gittest.Run(t, dir, "checkout", "--detach")
			worktree := filepath.Join(t.TempDir(), "worktree")
			gittest.Run(t, dir, "worktree", "add", worktree, "main")
			return worktree
		}},
		{name: "references written as links", checkout: func(t *testing.T, source string) string {
			link(t, "refs/heads/main", filepath.Join(source, ".git", "HEAD"))
			link(t, "refs/remotes/origin/main", filepath.Join(source, ".git", "refs", "remotes", "origin", "HEAD"))
			return source
		}},
		{name: "references elsewhere", leadsOut: ".git/refs", checkout: func(t *testing.T, source string) string {
			outside := filepath.Join(t.TempDir(), "outside")
			refs := filepath.Join(source, ".git", "refs")
			testutil.FailErr(t, "move references out", os.Rename(refs, outside))
			link(t, outside, refs)
			return source
		}},
	}
	operate := func(req OperationRequest) func(*testing.T, string) error {
		return func(t *testing.T, dir string) error {
			result, err := NewManager().Operate(t.Context(), dir, req)
			if err == nil && result.Status != OperationCompleted {
				t.Errorf("result = %+v", result)
			}
			return err
		}
	}
	commit := func(paths ...string) func(*testing.T, string) error {
		return func(t *testing.T, dir string) error {
			operationWrite(t, dir, "shared.txt", "changed\n")
			oid, err := NewManagerAt(t.TempDir()).Commit(t.Context(), dir, GitCommitOpts{Message: "Change", Paths: paths})
			if head := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD")); err == nil && oid != head {
				t.Errorf("commit = %q, want %q", oid, head)
			}
			return err
		}
	}
	operations := []struct {
		name string
		// looks says that no reference decides what the operation does.
		looks bool
		run   func(t *testing.T, dir string) error
	}{
		{"status", true, func(t *testing.T, dir string) error {
			status, err := NewManager().Status(t.Context(), dir)
			if err == nil && status.Branch != "main" {
				t.Errorf("branch = %q", status.Branch)
			}
			return err
		}},
		{"history", true, func(t *testing.T, dir string) error {
			log, err := NewManager().RefLogHead(t.Context(), dir, 5)
			if err == nil && len(log) == 0 {
				t.Error("no movement of HEAD")
			}
			return err
		}},
		{"references", false, func(t *testing.T, dir string) error {
			for _, ref := range []string{"HEAD", "refs/heads/feature", "refs/bisect/bad", "refs/remotes/origin/HEAD"} {
				want := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", ref))
				if oid, exists, err := ResolveFullRef(t.Context(), dir, ref); err != nil {
					return err
				} else if !exists || oid != want {
					t.Errorf("%s = %q, %t, want %q", ref, oid, exists, want)
				}
			}
			return nil
		}},
		{"stash list", false, func(t *testing.T, dir string) error {
			stashes, err := NewManager().ListStashes(t.Context(), dir, 0, 5)
			if len(stashes) != 0 {
				t.Errorf("stashes = %+v", stashes)
			}
			return err
		}},
		{"stage", false, func(t *testing.T, dir string) error {
			operationWrite(t, dir, "shared.txt", "changed\n")
			return operate(OperationRequest{Kind: "add", Paths: []string{"shared.txt"}})(t, dir)
		}},
		{"commit", false, commit()},
		{"commit of a path", false, commit("shared.txt")},
		{"stash", false, func(t *testing.T, dir string) error {
			operationWrite(t, dir, "shared.txt", "changed\n")
			return operate(OperationRequest{Kind: "stash", Action: "save", Paths: []string{"shared.txt"}})(t, dir)
		}},
		{"reset", false, operate(OperationRequest{Kind: "reset", Mode: "hard", Ref: "feature"})},
		{"merge", false, operate(OperationRequest{Kind: "merge", Ref: "feature"})},
		{"new branch", false, operate(OperationRequest{Kind: "checkout", Branch: "topic", Create: true})},
		{"checkout", false, operate(OperationRequest{Kind: "checkout", Branch: "feature"})},
	}
	for _, kind := range kinds {
		for _, operation := range operations {
			t.Run(kind.name+"/"+operation.name, func(t *testing.T) {
				t.Parallel()
				source := operationFixture(t)
				gittest.Run(t, source, "checkout", "-b", "feature")
				operationWrite(t, source, "added.txt", "added\n")
				gittest.CommitAll(t, source, "Add a file")
				gittest.Run(t, source, "checkout", "main")
				gittest.Run(t, source, "update-ref", "refs/remotes/origin/main", "main")
				gittest.Run(t, source, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/main")
				dir := kind.checkout(t, source)
				gittest.Run(t, dir, "update-ref", "refs/bisect/bad", "main")
				err := operation.run(t, dir)
				var refusal *OperationError
				if !errors.As(err, &refusal) {
					refusal = &OperationError{}
				}
				if kind.leadsOut == "" || operation.looks {
					if err != nil {
						t.Fatalf("error = %v, %v", err, refusal.Paths)
					}
				} else if !errors.Is(err, ErrUnsafeGitStorage) || len(refusal.Paths) == 0 || refusal.Paths[0] != kind.leadsOut {
					t.Fatalf("error = %v, %v, want a refusal that names %s", err, refusal.Paths, kind.leadsOut)
				}
			})
		}
	}
}

// Only a checkout whose whole storage is linked to one Git directory shares it.
func TestLinksToSeveralPlacesAreNoSharedStorage(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		setup      func(t *testing.T) (dir, ref string)
		wantReason RefusalReason
		want       []string
	}{
		"references of another repository": {
			setup: func(t *testing.T) (string, string) {
				dir := filepath.Join(t.TempDir(), "workdir")
				gittest.NewWorkdir(t, operationFixture(t), dir)
				part := filepath.Join(dir, ".git", "refs")
				testutil.FailErr(t, "remove link", os.Remove(part))
				testutil.FailErr(t, "link to another repository", os.Symlink(filepath.Join(operationFixture(t), ".git", "refs"), part))
				return dir, "refs/heads/main"
			},
			wantReason: RefusedStorageLinkNotFollowed,
			want:       []string{".git/refs", ".git/config", ".git/info", ".git/objects", ".git/packed-refs"},
		},
		"a folder of its own": {
			setup: func(t *testing.T) (string, string) {
				dir := filepath.Join(t.TempDir(), "workdir")
				gittest.NewWorkdir(t, operationFixture(t), dir)
				part := filepath.Join(dir, ".git", "info")
				testutil.FailErr(t, "remove link", os.Remove(part))
				testutil.FailErr(t, "create folder", os.Mkdir(part, 0o755))
				return dir, "refs/heads/main"
			},
			wantReason: RefusedStorageLinkNotFollowed,
			want:       []string{".git/refs", ".git/info"},
		},
		"source folder moved away": {
			setup: func(t *testing.T) (string, string) {
				source := operationFixture(t)
				dir := filepath.Join(t.TempDir(), "workdir")
				gittest.NewWorkdir(t, source, dir)
				moved := filepath.Join(t.TempDir(), "moved-source")
				testutil.FailErr(t, "move source away", os.Rename(source, moved))
				return dir, "refs/heads/main"
			},
			wantReason: RefusedLinkedStorageMissing,
			want:       []string{".git/refs"},
		},
		"deep link inside refs": {
			setup: func(t *testing.T) (string, string) {
				source := operationFixture(t)
				dir := filepath.Join(t.TempDir(), "workdir")
				gittest.NewWorkdir(t, source, dir)
				outside := filepath.Join(t.TempDir(), "outside-ref")
				testutil.FailErr(t, "write outside ref", os.WriteFile(outside, []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o600))
				testutil.FailErr(t, "link deep ref", os.Symlink(outside, filepath.Join(source, ".git", "refs", "heads", "x")))
				return dir, "refs/heads/x"
			},
			wantReason: RefusedStorageLinkNotFollowed,
			want:       []string{".git/refs/heads/x"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir, ref := test.setup(t)
			oid, _, err := ResolveFullRef(t.Context(), dir, ref)
			var refusal *OperationError
			if !errors.Is(err, ErrUnsafeGitStorage) || !errors.As(err, &refusal) || refusal.Reason != test.wantReason || !slices.Equal(refusal.Paths, test.want) {
				t.Fatalf("ref %s = %q, %v, %+v, want reason %q and paths %v", ref, oid, err, refusal, test.wantReason, test.want)
			}
		})
	}
}

// A worktree is registered with the Git directory it was made from, wherever the
// storage of that directory is.
func TestAStaleRegistrationIsRemovedWhereItWasMade(t *testing.T) {
	t.Parallel()
	source := operationFixture(t)
	dir := filepath.Join(t.TempDir(), "workdir")
	gittest.NewWorkdir(t, source, dir)
	worktree := filepath.Join(gitrepo.CanonicalDir(t.TempDir()), "worktree")
	gittest.Run(t, dir, "worktree", "add", "-b", "work", worktree)
	testutil.FailErr(t, "remove worktree", os.RemoveAll(worktree))
	testutil.FailErr(t, "remove registration", NewManager().RemoveStaleWorktreeRegistration(t.Context(), dir, worktree))
	if list := gittest.Run(t, dir, "worktree", "list", "--porcelain"); strings.Contains(list, worktree) {
		t.Fatalf("worktrees = %s", list)
	}
}

func TestARestoreNoticesNewSettingsInLinkedStorage(t *testing.T) {
	t.Parallel()
	source := operationFixture(t)
	dir := filepath.Join(t.TempDir(), "workdir")
	gittest.NewWorkdir(t, source, dir)
	operationWrite(t, dir, "shared.txt", "changed\n")
	review, err := prepareRestoreReview(t.Context(), dir, "", restoreMode{worktree: true}, []string{"shared.txt"})
	testutil.FailErr(t, "review restore", err)
	defer review.close()
	gittest.Run(t, source, "config", "core.autocrlf", "true")
	var refusal *OperationError
	if err := review.validate(t.Context(), dir); !errors.As(err, &refusal) {
		t.Fatalf("error = %v, want a refusal", err)
	}
}

// Git keeps a bisect session in the worktree it was started in, so one there neither
// changes nor clears the marks of another worktree.
func TestABisectSessionStaysInItsWorktree(t *testing.T) {
	t.Parallel()
	source := operationFixture(t)
	dir := filepath.Join(t.TempDir(), "worktree")
	gittest.Run(t, source, "worktree", "add", "-b", "work", dir)
	head := strings.TrimSpace(gittest.Run(t, source, "rev-parse", "HEAD"))
	other := strings.TrimSpace(gittest.Run(t, source, "commit-tree", "-m", "Other", "HEAD^{tree}"))
	gittest.Run(t, source, "update-ref", "refs/bisect/bad", other)
	testutil.FailErr(t, "write session", WriteBisect(t.Context(), dir, nil, "", map[string]string{"refs/bisect/bad": head}))
	refs := func(dir string) string {
		return strings.TrimSpace(gittest.Run(t, dir, "for-each-ref", "--format=%(objectname)", "refs/bisect/"))
	}
	if here, there := refs(dir), refs(source); here != head || there != other {
		t.Fatalf("marks = %q in the worktree, %q elsewhere", here, there)
	}
	_, err := ClearBisect(t.Context(), dir)
	testutil.FailErr(t, "clear session", err)
	if here, there := refs(dir), refs(source); here != "" || there != other {
		t.Fatalf("marks after the session = %q in the worktree, %q elsewhere", here, there)
	}
}

// Who clears marks learns which are gone, also when Git cannot delete all of them.
func TestClearingABisectNamesWhatItDeleted(t *testing.T) {
	t.Parallel()
	dir := operationFixture(t)
	head := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	bad := BisectMark{Ref: "refs/bisect/bad", Object: head}
	good := BisectMark{Ref: "refs/bisect/good-" + head, Object: head}
	for _, mark := range []BisectMark{bad, good} {
		gittest.Run(t, dir, "update-ref", mark.Ref, mark.Object)
	}
	lock := filepath.Join(dir, ".git", filepath.FromSlash(good.Ref)+".lock")
	testutil.FailErr(t, "lock a mark", os.WriteFile(lock, nil, 0o644))
	if deleted, err := ClearBisect(t.Context(), dir); err == nil || !slices.Equal(deleted, []BisectMark{bad}) {
		t.Fatalf("deleted = %+v, %v, want %+v and an error", deleted, err, bad)
	}
	testutil.FailErr(t, "unlock", os.Remove(lock))
	if deleted, err := ClearBisect(t.Context(), dir); err != nil || !slices.Equal(deleted, []BisectMark{good}) {
		t.Fatalf("deleted = %+v, %v, want %+v", deleted, err, good)
	}
}
