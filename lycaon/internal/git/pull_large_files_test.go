package git

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Large files arrive before the checkout changes: one the remote cannot
// deliver refuses the pull instead of stopping it halfway through the files.
func TestPullFetchesLargeFilesBeforeItChangesTheCheckout(t *testing.T) {
	// The person's own git-lfs, if any, is never the one that runs.
	other := t.TempDir()
	testutil.FailErr(t, "write another git-lfs", os.WriteFile(filepath.Join(other, "git-lfs"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	t.Setenv("PATH", other+string(filepath.ListSeparator)+os.Getenv("PATH"))
	bareParent, author, readerParent := t.TempDir(), t.TempDir(), t.TempDir()
	bare := filepath.Join(bareParent, "origin.git")
	reader := filepath.Join(readerParent, "reader")
	runIn := func(dir string, args ...string) {
		t.Helper()
		opts := hermeticOpts(0)
		opts.Identity = &gitexec.Identity{Name: "Ann", Email: "ann@example.test"}
		if out, code, err := gitexec.Run(t.Context(), dir, args, opts); err != nil || code != 0 {
			t.Fatalf("git %v: %d %v %s", args, code, err, out)
		}
	}
	runIn(bareParent, "init", "-q", "--bare", "-b", "main", bare)
	url := "file://" + bare
	run := func(args ...string) {
		t.Helper()
		runIn(author, args...)
	}
	// A comma separates git-lfs path filters and cannot be escaped.
	large := "large, one.bin"
	publish := func(content string) {
		t.Helper()
		for name, body := range map[string]string{".gitattributes": "*.bin filter=lfs -text\n", large: content, "a.txt": content} {
			testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(author, name), []byte(body), 0o644))
		}
		run("add", "-A")
		run("commit", "-q", "-m", "publish")
		if out, code, err := gitexec.RunLFS(t.Context(), author, []string{"push", "origin", "main"}, hermeticOpts(0)); err != nil || code != 0 {
			t.Fatalf("publish large files: %d %v %s", code, err, out)
		}
		run("push", "-q", "origin", "main")
	}
	run("init", "-q", "-b", "main")
	run("remote", "add", "origin", url)
	publish("one\n")
	runIn(readerParent, "clone", "-q", url, reader)
	read := func(name string) string {
		t.Helper()
		content, err := os.ReadFile(filepath.Join(reader, name))
		testutil.FailErr(t, "read "+name, err)
		return string(content)
	}
	manager := NewManager()

	publish("two\n")
	testutil.FailErr(t, "pull", manager.Pull(t.Context(), reader))
	if got := read(large); got != "two\n" {
		t.Fatalf("pulled large file = %q, want its content", got)
	}

	publish("three\n")
	testutil.FailErr(t, "lose the large files", os.RemoveAll(filepath.Join(bare, "lfs")))
	head, err := manager.HeadSHA(t.Context(), reader)
	testutil.FailErr(t, "read HEAD", err)
	if err := manager.Pull(t.Context(), reader); err == nil {
		t.Fatal("a pull without its large file succeeded")
	}
	after, err := manager.HeadSHA(t.Context(), reader)
	testutil.FailErr(t, "read HEAD", err)
	if small, big := read("a.txt"), read(large); after != head || small != "two\n" || big != "two\n" {
		t.Fatalf("a refused pull left HEAD %s (was %s), a.txt %q, large file %q", after, head, small, big)
	}

	// With no large file to be had anywhere, only a pull that moves the branch
	// needs one.
	testutil.FailErr(t, "change the large file here", os.WriteFile(filepath.Join(reader, large), []byte("mine\n"), 0o644))
	runIn(reader, "commit", "-q", "-am", "mine")
	testutil.FailErr(t, "lose the local copies", os.RemoveAll(filepath.Join(reader, ".git", "lfs", "objects")))
	head, err = manager.HeadSHA(t.Context(), reader)
	testutil.FailErr(t, "read HEAD", err)
	var refusal *PullRefusal
	if err := manager.Pull(t.Context(), reader); !errors.As(err, &refusal) || refusal.Reason != PullBranchesDiverged {
		t.Fatalf("a diverged pull = %v, want its own refusal", err)
	}
	run("push", "-q", "--force", "origin", "HEAD~1:main")
	testutil.FailErr(t, "pull while ahead", manager.Pull(t.Context(), reader))
	if after, err := manager.HeadSHA(t.Context(), reader); err != nil || after != head {
		t.Fatalf("pulls with nothing to take moved HEAD from %s to %s, %v", head, after, err)
	}
}
