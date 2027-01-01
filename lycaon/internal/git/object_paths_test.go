package git

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Contents a commit, the index or a file holds are found wherever they lie, and
// contents that lie nowhere are never taken for known ones.
func TestObjectPathsFindEveryHolder(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	write := func(name, body string) {
		path := filepath.Join(root, filepath.FromSlash(name))
		testutil.FailErr(t, "create a folder", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write a file", os.WriteFile(path, []byte(body), 0o600))
	}
	run := func(args ...string) string { return strings.TrimSpace(gittest.Run(t, root, args...)) }
	stored := func(body string) string {
		write("loose", body)
		object := run("hash-object", "-w", "loose")
		testutil.FailErr(t, "remove the file", os.Remove(filepath.Join(root, "loose")))
		return object
	}
	want := func(state, selector string, unplaced bool, paths ...string) {
		t.Helper()
		got, object, err := ObjectPaths(t.Context(), root, selector)
		testutil.FailErr(t, "find "+state, err)
		slices.Sort(got)
		if !slices.Equal(got, paths) || (object != "") != unplaced {
			t.Errorf("%s: paths = %q, unplaced = %q, want %q, %v", state, got, object, paths, unplaced)
		}
	}
	write(".gitignore", "ignored\n")
	write("a/key", "first\n")
	write("a/line\nbreak", "with newline")
	gittest.CommitAll(t, root, "first")
	first := run("rev-parse", "HEAD:a/key")
	odd := run("rev-parse", "HEAD:a/line\nbreak")
	testutil.FailErr(t, "delete old file", os.Remove(filepath.Join(root, "a", "line\nbreak")))
	write("a/key", "second\n")
	write("b/key", "second\n")
	gittest.CommitAll(t, root, "second")
	want("a current version in two files", run("rev-parse", "HEAD:a/key"), false, "a/key", "b/key")
	want("a folder", run("rev-parse", "HEAD:a"), false, "a", "b")
	want("an exact historical path", odd, false, "a/line\nbreak")
	want("an earlier version", first, false, "a/key")
	want("the tree of an earlier commit", run("rev-parse", "HEAD~1^{tree}"), false)
	want("a commit", "HEAD~1", false)
	want("an empty file", stored(""), false)

	write("ignored", "ignored contents\n")
	want("an ignored file", stored("ignored contents\n"), false, "ignored")
	write("b/key", "staged\n")
	run("add", "b/key")
	staged := run("rev-parse", ":b/key")
	want("a staged version", staged, false, "b/key")
	run("reset", "-q", "--hard")
	want("a version left over from staging", staged, true)

	// A shallow boundary can change which objects have a path even
	// when no tip moves. Remove earlier starting points first.
	run("reflog", "expire", "--expire=now", "--all")
	want("history without reflogs", first, false, "a/key")
	shallow := filepath.Join(root, ".git", "shallow")
	testutil.FailErr(t, "limit history", os.WriteFile(shallow, []byte(run("rev-parse", "HEAD")+"\n"), 0o600))
	want("history behind shallow boundary", first, true)
	testutil.FailErr(t, "restore history", os.Remove(shallow))
	want("complete history again", first, false, "a/key")

	// The history read above no longer holds.
	write("c/key", "third\n")
	gittest.CommitAll(t, root, "third")
	third := run("rev-parse", "HEAD:c/key")
	run("reset", "-q", "--hard", "HEAD~1")
	want("a version only the reflog holds", third, false, "c/key")
}

// A history walk that exceeds its read timeout leaves the object unplaced so
// the caller can ask instead of failing the command, while caller cancellation
// still returns an error.
func TestObjectPathsTreatsHistoryWalkTimeoutAsUnplaced(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	write := func(name, body string) {
		path := filepath.Join(root, filepath.FromSlash(name))
		testutil.FailErr(t, "create a folder", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write a file", os.WriteFile(path, []byte(body), 0o600))
	}
	write("a/key", "first\n")
	gittest.CommitAll(t, root, "first")
	first := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD:a/key"))
	write("a/key", "second\n")
	gittest.CommitAll(t, root, "second")

	latestHistory.Lock()
	latestHistory.objectHistory = objectHistory{}
	latestHistory.Unlock()
	prev := historyWalkTimeout
	historyWalkTimeout = time.Nanosecond
	t.Cleanup(func() { historyWalkTimeout = prev })

	got, unplaced, err := ObjectPaths(t.Context(), root, first)
	testutil.FailErr(t, "object paths on walk timeout", err)
	if len(got) != 0 || unplaced != first {
		t.Fatalf("ObjectPaths on timeout = (%q, %q), want ([], %q)", got, unplaced, first)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := ObjectPaths(canceled, root, first); err == nil {
		t.Fatal("ObjectPaths with canceled caller context returned nil error")
	}
}
