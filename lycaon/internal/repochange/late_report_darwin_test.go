//go:build darwin && cgo

package repochange_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsevents"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Check results belong to a source revision. A late macOS report of a change
// from before the watch must not age them; a report of a new change must.
func TestLateReportKeepsTheSourceRevision(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	source := filepath.Join(root, "main.go")
	testutil.FailErr(t, "write source", os.WriteFile(source, []byte("package main\n"), 0o600))
	repochangetest.Settle(t, root)
	repochangetest.Watch(t, root)

	checked, _ := invocation.SourceRevisionForRoot(root)
	if checked == "" {
		t.Fatal("the watched root has no source revision")
	}
	repochange.DeliverNativeForTest(t, root, fsevents.Event{Path: source, Flags: fsevents.ItemIsFile | fsevents.ItemCreated})
	if got, _ := invocation.SourceRevisionForRoot(root); got != checked {
		t.Fatalf("revision after a late report = %q, want %q", got, checked)
	}

	testutil.FailErr(t, "change source", os.WriteFile(source, []byte("package main\n\nfunc main() {}\n"), 0o600))
	repochange.DeliverNativeForTest(t, root, fsevents.Event{Path: source, Flags: fsevents.ItemIsFile | fsevents.ItemModified})
	if got, _ := invocation.SourceRevisionForRoot(root); got == checked {
		t.Fatal("a report of a new change kept the source revision")
	}
}
