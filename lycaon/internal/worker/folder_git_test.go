package worker

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestOnlyRecoverableRepositoryStateAllowsRemoval(t *testing.T) {
	for _, change := range []string{"status", "commit", "another branch", "detached", "tag", "stash", "index", "new repo", "hook", "info", "private file", "unknown object", "symbolic ref", "missing project object"} {
		t.Run(change, func(t *testing.T) {
			selector := platform.NewSelector(platform.Config{})
			selector.Confinement = nil
			f := newLayeredWorkerFixture(t, selector)
			job := f.claim(t)
			root := job.WorkspaceRoot
			git := func(args ...string) string { return gittest.Run(t, root, args...) }
			git("status", "--porcelain")
			before := strings.TrimSpace(git("rev-parse", "HEAD"))
			main := filepath.Join(root, "main.go")
			write := func(path string) {
				testutil.FailErr(t, "parent", os.MkdirAll(filepath.Dir(path), 0o700))
				testutil.FailErr(t, "write unique bytes", os.WriteFile(path, []byte(job.ID), 0o600))
			}
			var read func() string
			switch change {
			case "commit", "another branch", "detached":
				if change == "another branch" {
					git("branch", "other")
				}
				if change == "detached" {
					git("checkout", "--detach")
				}
				write(main)
				gittest.CommitAll(t, root, "preserve work")
				ref := "HEAD"
				if change == "another branch" {
					ref = "saved"
					git("branch", ref)
					git("checkout", "other")
				} else {
					git("restore", "--source="+before, "--worktree", "main.go")
				}
				read = func() string { return git("show", ref+":main.go") }
			case "tag":
				git("tag", "saved")
				read = func() string { return git("rev-parse", "refs/tags/saved") }
			case "stash":
				write(main)
				git("stash", "push")
				read = func() string { return git("show", "stash:main.go") }
			case "index":
				write(main)
				git("add", "main.go")
				git("restore", "--source=HEAD", "--worktree", "main.go")
				read = func() string { return git("show", ":main.go") }
			case "new repo":
				dir := filepath.Join(root, "second")
				write(filepath.Join(dir, "file"))
				gittest.InitCommit(t, dir, "independent")
				testutil.FailErr(t, "keep only repository", os.Remove(filepath.Join(dir, "file")))
				read = func() string { return gittest.Run(t, dir, "show", "HEAD:file") }
			case "missing project object":
				path := filepath.Join(f.source, ".git", "objects", before[:2], before[2:])
				testutil.FailErr(t, "remove source commit", os.Rename(path, filepath.Join(t.TempDir(), "removed")))
				read = func() string { return git("show", "HEAD:main.go") }
			case "symbolic ref":
				git("symbolic-ref", "refs/heads/alias", "refs/heads/target")
				read = func() string { return git("symbolic-ref", "refs/heads/alias") }
			case "hook", "info", "private file", "unknown object":
				path := filepath.Join(root, ".git", map[string]string{"hook": "hooks/post-commit", "info": "info/only", "private file": "notes.txt", "unknown object": "objects/notes"}[change])
				write(path)
				read = func() string {
					b, err := os.ReadFile(path)
					testutil.FailErr(t, "read unique bytes", err)
					return string(b)
				}
			}
			var want string
			if read != nil {
				want = read()
			}
			err := f.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: job.ID, Root: root})
			if read == nil {
				testutil.FailErr(t, "release after status", err)
				if _, err := os.Lstat(root); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("working tree remains after status: %v", err)
				}
			} else if err == nil || want == "" || read() != want {
				t.Fatalf("unpublished %s was not kept intact: %v", change, err)
			}
		})
	}
}
