package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workscope"
)

func TestNewWorktreeWatcherAndDirWatchedBoundaries(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(sub, 0o755))

	w, err := newWorktreeWatcher(root, 64, nil, newRepositoryWatches(64, nil, &workscope.Group{}))
	testutil.FailErr(t, "newWorktreeWatcher", err)
	defer func() { _ = w.watcher.Close() }()

	if w.rootInfo == nil || !w.rootInfo.IsDir() {
		t.Fatalf("expected valid rootInfo dir, got %v", w.rootInfo)
	}

	reg := &watcherRegistry{byDir: map[string]*worktreeWatcher{canonicalDir(root): w}}

	// Positive: registered root is watched.
	if !reg.DirWatched(root, ".") {
		t.Fatal("DirWatched(root, \".\") = false, want true")
	}

	// Negative: traversal outside root, empty root, or nil registry returns false.
	if reg.DirWatched(root, "../outside") {
		t.Fatal("DirWatched accepted ../outside traversal")
	}
	if reg.DirWatched("", ".") {
		t.Fatal("DirWatched accepted empty root")
	}
	var nilReg *watcherRegistry
	if nilReg.DirWatched(root, ".") {
		t.Fatal("nil watcherRegistry returned true")
	}
}
