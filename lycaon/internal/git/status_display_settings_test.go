package git

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// Repository display settings for submodules, renames, and untracked files
// must not hide changes or split renames in host status reads.
func TestStatusReadsIgnoreDisplaySettings(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve repository", err)
	gittest.Init(t, root)

	module := filepath.Join(root, "module")
	gittest.Run(t, root, "init", "module")
	gittest.Run(t, module, "commit", "--allow-empty", "-m", "first")

	testutil.FailErr(t, "write gitignore", os.WriteFile(filepath.Join(root, ".gitignore"), []byte("ignored.txt\n"), 0o644))
	testutil.FailErr(t, "write tracked", os.WriteFile(filepath.Join(root, "old.txt"), []byte("line one\nline two\nline three\n"), 0o644))
	gittest.CommitAll(t, root, "initial")

	// Advance the submodule, stage a rename, and create an ignored file.
	gittest.Run(t, module, "commit", "--allow-empty", "-m", "second")
	gittest.Run(t, root, "mv", "old.txt", "new.txt")
	testutil.FailErr(t, "write ignored", os.WriteFile(filepath.Join(root, "ignored.txt"), []byte("secret\n"), 0o644))

	// Configure repository display settings that would hide submodules, disable
	// rename detection, or hide untracked files.
	gittest.Run(t, root, "config", "diff.ignoreSubmodules", "all")
	gittest.Run(t, root, "config", "status.renames", "false")
	gittest.Run(t, root, "config", "diff.renames", "false")
	gittest.Run(t, root, "config", "status.showUntrackedFiles", "no")

	mgr := NewManager()
	ctx := t.Context()

	t.Run("Status", func(t *testing.T) {
		status, err := mgr.Status(ctx, root)
		testutil.FailErr(t, "Status", err)
		if !status.Dirty {
			t.Fatalf("Status.Dirty = false, want true: %+v", status)
		}
		byPath := make(map[string]GitStatusEntry, len(status.Files))
		for _, entry := range status.Files {
			byPath[entry.Path] = entry
		}
		if _, ok := byPath["module"]; !ok {
			t.Errorf("Status missing modified submodule: %+v", status.Files)
		}
		renamed, ok := byPath["new.txt"]
		if !ok || renamed.Status != "R " || renamed.OldPath != "old.txt" {
			t.Errorf("Status rename = %+v (found=%v), want R  new.txt <- old.txt; all=%+v", renamed, ok, status.Files)
		}
	})

	t.Run("ChangedPaths", func(t *testing.T) {
		paths, err := mgr.ChangedPaths(ctx, root)
		testutil.FailErr(t, "ChangedPaths", err)
		for _, want := range []string{"module", "new.txt", "old.txt"} {
			if !slices.Contains(paths, want) {
				t.Errorf("ChangedPaths = %v, missing %q", paths, want)
			}
		}
	})

	t.Run("CommitStatus", func(t *testing.T) {
		status, err := mgr.CommitStatus(ctx, root)
		testutil.FailErr(t, "CommitStatus", err)
		byPath := make(map[string]CommitStatusFile, len(status.Files))
		for _, entry := range status.Files {
			byPath[entry.Path] = entry
		}
		sub, ok := byPath["module"]
		if !ok || !strings.HasPrefix(sub.Submodule, "S") {
			t.Errorf("CommitStatus submodule = %+v (found=%v), want submodule entry; all=%+v", sub, ok, status.Files)
		}
		renamed, ok := byPath["new.txt"]
		if !ok || renamed.Status != "R." || renamed.FromPath != "old.txt" {
			t.Errorf("CommitStatus rename = %+v (found=%v), want R. new.txt <- old.txt; all=%+v", renamed, ok, status.Files)
		}
	})

	t.Run("StatusIgnored", func(t *testing.T) {
		entries, err := mgr.StatusIgnored(ctx, root, []string{"ignored.txt", "new.txt"})
		testutil.FailErr(t, "StatusIgnored", err)
		if len(entries) != 1 || entries[0].Path != "ignored.txt" || entries[0].Status != "!!" {
			t.Errorf("StatusIgnored = %+v, want single ignored.txt entry", entries)
		}
	})
}
