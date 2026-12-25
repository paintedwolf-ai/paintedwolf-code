package git

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A comma separates git-lfs path filters and cannot be escaped.
const largeFile = "large, one.bin"

// largeFileScene is a clone whose current branch holds "one" and whose other
// branch holds "two", with only the content of its own checkout.
type largeFileScene struct {
	changeScene
	remoteDir string
}

func (s largeFileScene) git(t *testing.T, args ...string) {
	t.Helper()
	opts := hermeticOpts(0)
	opts.Identity = &gitexec.Identity{Name: "Ann", Email: "ann@example.test"}
	if out, code, err := gitexec.Run(t.Context(), s.repo, args, opts); err != nil || code != 0 {
		t.Fatalf("git %v: %d %v %s", args, code, err, out)
	}
}

func (s largeFileScene) publish(t *testing.T, branch, content string) {
	t.Helper()
	s.write(t, ".gitattributes", "*.bin filter=lfs -text\n")
	s.write(t, largeFile, content)
	s.write(t, "a.txt", content)
	s.git(t, "add", "-A")
	s.git(t, "commit", "-q", "-m", content)
	if out, code, err := gitexec.RunLFS(t.Context(), s.repo, []string{"push", "origin", branch}, hermeticOpts(0)); err != nil || code != 0 {
		t.Fatalf("publish large files: %d %v %s", code, err, out)
	}
	s.git(t, "push", "-q", "origin", branch)
}

func (s largeFileScene) remote() string { return filepath.Join(s.remoteDir, "origin.git") }

func newLargeFileScene(t *testing.T) largeFileScene {
	t.Helper()
	root := t.TempDir()
	remoteDir := t.TempDir()
	author := largeFileScene{changeScene: changeScene{mgr: NewManager(), root: root, repo: filepath.Join(root, "author")}, remoteDir: remoteDir}
	reader := author
	reader.repo = filepath.Join(root, "reader")
	url := "file://" + author.remote()
	gitx(t, "", "init", "-q", "--bare", "-b", "main", author.remote())
	gitx(t, "", "init", "-q", "-b", "main", author.repo)
	author.git(t, "remote", "add", "origin", url)
	author.publish(t, "main", "one\n")
	author.git(t, "checkout", "-q", "-b", "feature")
	author.publish(t, "feature", "two\n")
	gitx(t, "", "clone", "-q", url, reader.repo)
	return reader
}

// Large files arrive before a change begins. One the remote cannot deliver
// refuses the change, where Git would delete the file and then fail.
func TestLargeFilesArriveBeforeAnythingChanges(t *testing.T) {
	// The person's own git-lfs, if any, is never the one that runs.
	other := t.TempDir()
	testutil.FailErr(t, "write another git-lfs", os.WriteFile(filepath.Join(other, "git-lfs"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	t.Setenv("PATH", other+string(filepath.ListSeparator)+os.Getenv("PATH"))
	for name, change := range map[string]struct {
		prepare func(*testing.T, largeFileScene)
		run     func(context.Context, largeFileScene) error
		// file is where the content appears.
		file func(largeFileScene) string
		want string
	}{
		"pull": {
			prepare: func(t *testing.T, s largeFileScene) { s.git(t, "branch", "--set-upstream-to=origin/feature") },
			run:     func(ctx context.Context, s largeFileScene) error { return s.mgr.Pull(ctx, s.repo) },
		},
		"switch to a local branch": {
			prepare: func(t *testing.T, s largeFileScene) { s.git(t, "branch", "feature", "origin/feature") },
			run:     func(ctx context.Context, s largeFileScene) error { return s.mgr.Checkout(ctx, s.repo, "feature") },
		},
		"switch to a branch of the remote": {
			run: func(ctx context.Context, s largeFileScene) error { return s.mgr.Checkout(ctx, s.repo, "feature") },
		},
		"add a worktree": {
			run: func(ctx context.Context, s largeFileScene) error {
				return s.mgr.AddWorktree(ctx, s.repo, s.worktree(), "topic", "origin/feature")
			},
			file: func(s largeFileScene) string { return filepath.Join(s.worktree(), largeFile) },
		},
		"land a worktree": {
			prepare: func(t *testing.T, s largeFileScene) {
				opts := []string{"-c", "filter.lfs.smudge=", "-c", "filter.lfs.process=", "-c", "filter.lfs.required=false"}
				s.git(t, append(opts, "worktree", "add", "-q", "-b", "topic", s.worktree(), "origin/feature")...)
			},
			run: func(ctx context.Context, s largeFileScene) error { return land("topic")(ctx, s.changeScene) },
		},
		"stash": {
			prepare: func(t *testing.T, s largeFileScene) {
				s.write(t, largeFile, "mine\n")
				testutil.FailErr(t, "forget the committed content", os.RemoveAll(filepath.Join(s.repo, ".git", "lfs", "objects")))
			},
			run:  func(ctx context.Context, s largeFileScene) error { return s.mgr.Stash(ctx, s.repo, "Work") },
			want: "one\n",
		},
		"restore a file": {
			run: func(ctx context.Context, s largeFileScene) error {
				return s.mgr.Restore(ctx, s.repo, GitRestoreOpts{Paths: []string{largeFile}, Source: "origin/feature", Worktree: true,
					Review: func(context.Context, []RestoreFile) error { return nil }})
			},
		},
		"discard": {
			prepare: func(t *testing.T, s largeFileScene) {
				testutil.FailErr(t, "delete the large file", os.Remove(filepath.Join(s.repo, largeFile)))
				testutil.FailErr(t, "forget its content", os.RemoveAll(filepath.Join(s.repo, ".git", "lfs", "objects")))
			},
			run:  func(ctx context.Context, s largeFileScene) error { return s.mgr.DiscardAll(ctx, s.repo) },
			want: "one\n",
		},
	} {
		if change.want == "" {
			change.want = "two\n"
		}
		if change.file == nil {
			change.file = func(s largeFileScene) string { return filepath.Join(s.repo, largeFile) }
		}
		if change.prepare == nil {
			change.prepare = func(*testing.T, largeFileScene) {}
		}
		run := func(t *testing.T, s largeFileScene) {
			t.Helper()
			testutil.FailErr(t, "change", change.run(t.Context(), s))
			got, err := os.ReadFile(change.file(s))
			testutil.FailErr(t, "read the large file", err)
			if string(got) != change.want {
				t.Fatalf("large file = %q, want %q", got, change.want)
			}
		}
		t.Run(name+"/delivered", func(t *testing.T) {
			s := newLargeFileScene(t)
			change.prepare(t, s)
			run(t, s)
		})
		t.Run(name+"/not delivered", func(t *testing.T) {
			s := newLargeFileScene(t)
			change.prepare(t, s)
			testutil.FailErr(t, "lose the large files", os.RemoveAll(filepath.Join(s.remote(), "lfs")))
			if name == "pull" {
				// The fetch itself is allowed to move the remote's branches.
				s.git(t, "fetch", "-q")
			}
			before := s.state(t)
			err := change.run(t.Context(), s)
			var refused *LargeFilesError
			if !errors.As(err, &refused) || len(refused.Paths) != 1 || refused.Paths[0] != largeFile {
				t.Fatalf("change without its large file: %v", err)
			}
			if after := s.state(t); after != before {
				t.Fatalf("a refused change left\n%s\nwant\n%s", after, before)
			}
		})
		if name == "pull" {
			continue // a pull always asks its remote
		}
		t.Run(name+"/already here", func(t *testing.T) {
			s := newLargeFileScene(t)
			change.prepare(t, s)
			for _, branch := range []string{"origin/main", "origin/feature"} {
				if out, code, err := gitexec.RunLFS(t.Context(), s.repo, []string{"fetch", "origin", branch}, hermeticOpts(0)); err != nil || code != 0 {
					t.Fatalf("fetch: %d %v %s", code, err, out)
				}
			}
			s.git(t, "config", "remote.origin.url", "file://"+filepath.Join(s.root, "gone.git"))
			run(t, s)
		})
	}
}

// With no large file available anywhere, only a pull that moves the branch
// fetches one: a diverged branch is refused with its own reason, and an ahead
// branch stays up to date.
func TestPullThatDoesNotMoveSkipsLargeFiles(t *testing.T) {
	t.Parallel()
	s := newLargeFileScene(t)
	author := largeFileScene{changeScene: changeScene{mgr: s.mgr, root: s.root, repo: filepath.Join(s.root, "author")}, remoteDir: s.remoteDir}
	author.git(t, "checkout", "-q", "main")
	author.publish(t, "main", "two\n")
	testutil.FailErr(t, "change the large file here", os.WriteFile(filepath.Join(s.repo, largeFile), []byte("mine\n"), 0o644))
	s.git(t, "commit", "-q", "-am", "mine")
	testutil.FailErr(t, "lose local copies", os.RemoveAll(filepath.Join(s.repo, ".git", "lfs", "objects")))
	testutil.FailErr(t, "lose remote copies", os.RemoveAll(filepath.Join(s.remote(), "lfs", "objects")))
	head, err := s.mgr.HeadSHA(t.Context(), s.repo)
	testutil.FailErr(t, "read HEAD", err)
	var refusal *PullRefusal
	if err := s.mgr.Pull(t.Context(), s.repo); !errors.As(err, &refusal) || refusal.Reason != PullBranchesDiverged {
		t.Fatalf("a diverged pull = %v, want its own refusal", err)
	}
	author.git(t, "push", "-q", "--force", "origin", "HEAD~1:main")
	testutil.FailErr(t, "pull while ahead", s.mgr.Pull(t.Context(), s.repo))
	if after, err := s.mgr.HeadSHA(t.Context(), s.repo); err != nil || after != head {
		t.Fatalf("pull while ahead moved HEAD to %s (was %s, err %v)", after, head, err)
	}
}

// Checking out a branch that exists only on a non-origin remote fetches its
// large files from that remote rather than origin.
func TestCheckoutRemoteOnlyBranchFetchesFromOwningRemote(t *testing.T) {
	t.Parallel()
	s := newLargeFileScene(t)
	// Move the remote to "upstream" and point "origin" at a broken URL so any
	// query to origin fails.
	s.git(t, "remote", "add", "upstream", "file://"+s.remote())
	s.git(t, "fetch", "-q", "upstream")
	s.git(t, "remote", "set-url", "origin", "file://"+filepath.Join(s.root, "gone.git"))
	s.git(t, "update-ref", "-d", "refs/remotes/origin/feature")

	testutil.FailErr(t, "checkout from upstream", s.mgr.Checkout(t.Context(), s.repo, "feature"))
	got, err := os.ReadFile(filepath.Join(s.repo, largeFile))
	testutil.FailErr(t, "read large file", err)
	if string(got) != "feature\n" {
		t.Fatalf("large file = %q, want %q", got, "feature\n")
	}
}

// An agent's operation leaves large files as pointers, so one that would write
// such a file is refused before it changes anything.
func TestAgentOperationsNeverWriteLargeFiles(t *testing.T) {
	t.Parallel()
	for _, change := range repositoryChanges {
		if change.kind == "" {
			continue
		}
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			run := func(large bool) (wrote, same bool, err error) {
				s := newChangeScene(t)
				if change.prepare != nil {
					change.prepare(t, s)
				}
				if large {
					testutil.FailErr(t, "create attributes folder", os.MkdirAll(filepath.Join(s.repo, ".git", "info"), 0o755))
					testutil.FailErr(t, "mark every file", os.WriteFile(filepath.Join(s.repo, ".git", "info", "attributes"), []byte("* filter=lfs\n"), 0o644))
				}
				state, before := s.state(t), s.committedFilesOnDisk(t)
				err = change.run(t.Context(), s)
				return !maps.Equal(before, s.committedFilesOnDisk(t)), s.state(t) == state, err
			}
			writes, _, err := run(false)
			testutil.FailErr(t, "run without large files", err)
			wrote, same, err := run(true)
			var refused *OperationError
			lfs := errors.As(err, &refused) && refused.Reason == "lfs_change_unsupported"
			if err != nil && !lfs {
				t.Fatalf("with large files: %v", err)
			}
			if lfs && !same || wrote || writes && !lfs {
				t.Fatalf("writes files %v: refused %v, wrote %v, unchanged %v", writes, lfs, wrote, same)
			}
		})
	}
}

// committedFilesOnDisk reads the files that any branch knows; an operation may
// remove other files without reading their content.
func (s changeScene) committedFilesOnDisk(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	for _, path := range []string{"shared.txt", "kept.txt", "feature.txt"} {
		content, err := os.ReadFile(filepath.Join(s.repo, path))
		if err == nil {
			files[path] = string(content)
		} else if !os.IsNotExist(err) {
			testutil.FailErr(t, "read "+path, err)
		}
	}
	return files
}
