//go:build darwin || linux

package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/testutil"
)

// saveOver stands for another program that replaces a file whole, as editors do.
func saveOver(t *testing.T, name, body string) {
	t.Helper()
	staged := filepath.Join(t.TempDir(), "staged")
	testutil.FailErr(t, "write the other program's file", os.WriteFile(staged, []byte(body), 0o600))
	testutil.FailErr(t, "save it", os.Rename(staged, name))
}

// A landing that takes a folder away takes only what it recorded there, whenever the other save came.
func TestALandingKeepsWhatIsSavedInAFolderMeanwhile(t *testing.T) {
	source := inPrimary("source.txt")
	saves := map[string]func(t *testing.T, folder string) string{
		"a recorded file": func(t *testing.T, folder string) string {
			saveOver(t, filepath.Join(folder, "a"), "theirs")
			return "a"
		},
		"a recorded file in a subfolder": func(t *testing.T, folder string) string {
			saveOver(t, filepath.Join(folder, "nested", "b"), "theirs")
			return "nested/b"
		},
		"a new file": func(t *testing.T, folder string) string {
			saveOver(t, filepath.Join(folder, "new"), "theirs")
			return "new"
		},
		"a new file in a subfolder": func(t *testing.T, folder string) string {
			saveOver(t, filepath.Join(folder, "nested", "new"), "theirs")
			return "nested/new"
		},
		"a file over a link": func(t *testing.T, folder string) string {
			saveOver(t, filepath.Join(folder, "link"), "theirs")
			return "link"
		},
		"a file in place of the folder": func(t *testing.T, folder string) string {
			testutil.FailErr(t, "remove the folder", os.RemoveAll(folder))
			saveOver(t, folder, "theirs")
			return "."
		},
		"a file in place of a subfolder": func(t *testing.T, folder string) string {
			testutil.FailErr(t, "remove the subfolder", os.RemoveAll(filepath.Join(folder, "nested")))
			saveOver(t, filepath.Join(folder, "nested"), "theirs")
			return "nested"
		},
	}
	for _, action := range []PlannedActionKind{ActionDelete, ActionWriteRegular, ActionReplaceWithDirectory, ActionReplaceDirWithRegular, ActionSymlink, ActionHardLink} {
		for name, save := range saves {
			for _, looked := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/after the last look %v", action, name, looked), func(t *testing.T) {
					primary := seedProject(t, map[string]string{"source.txt": "source", "target/a": "before", "target/nested/b": "before", "target/link": "-> a"})
					folder := filepath.Join(primary, "target")
					txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "meanwhile"})
					testutil.FailErr(t, "begin", err)
					testutil.FailErr(t, "add roots", txn.addRoots(map[string]string{"primary": primary}))
					changes, names, err := txn.canonicalChanges([]PlannedChange{{
						Path: inPrimary("target"), Action: action, Mode: 0o700, MergedBytes: []byte("ours"), LinkTarget: "ours", HardLinkSource: &source,
					}})
					testutil.FailErr(t, "place the change", err)
					testutil.FailErr(t, "record the folder", txn.addTargets(changes, names))
					var saved string
					if !looked {
						saved = save(t, folder)
					}
					was, err := txn.verifyRecorded(changes[0])
					if looked {
						testutil.FailErr(t, "look at the folder", err)
						saved = save(t, folder)
					}
					if err == nil {
						err = txn.targets.applyPlannedChange(changes[0], was)
					}
					if !errors.Is(err, ErrStalePreviewTargetChanged) {
						t.Errorf("landing = %v, want a changed target", err)
					}
					if body, err := os.ReadFile(filepath.Join(folder, filepath.FromSlash(saved))); err != nil || string(body) != "theirs" {
						t.Fatalf("the other program's file = %q, %v", body, err)
					}
				})
			}
		}
	}
}

// Undoing a landing leaves what another program saves at any moment of it, for every way a name is
// given back.
func TestARollbackKeepsWhatIsSavedMeanwhile(t *testing.T) {
	linksUnavailable := func(fseffect.HardLinkRequest) error { return fseffect.ErrUnsupported }
	for _, way := range []struct {
		name    string
		seed    map[string]string
		alias   bool
		retain  func(fseffect.HardLinkRequest) error
		changes []PlannedChange
	}{
		{name: "the kept file", seed: map[string]string{"target": "before"}, changes: []PlannedChange{writeChange("target", "ours")}},
		{name: "the kept content", seed: map[string]string{"target": "before"}, retain: linksUnavailable, changes: []PlannedChange{writeChange("target", "ours")}},
		{name: "a removed file", seed: map[string]string{"target": "before"}, changes: []PlannedChange{deleteChange("target")}},
		{name: "another name of the file", seed: map[string]string{"first": "before"}, alias: true, changes: []PlannedChange{writeChange("first", "ours"), writeChange("target", "ours")}},
		{name: "a name left alone", seed: map[string]string{"first": "before"}, alias: true, retain: linksUnavailable, changes: []PlannedChange{writeChange("target", "ours")}},
		{name: "a link", seed: map[string]string{"target": "-> before"}, changes: []PlannedChange{writeChange("target", "ours")}},
		{name: "a free name", changes: []PlannedChange{writeChange("target", "ours")}},
		{name: "a free name for a folder", changes: []PlannedChange{{Path: inPrimary("target"), Action: ActionMkdir, Mode: 0o700}}},
	} {
		t.Run(way.name, func(t *testing.T) {
			// undo saves before operation at of the rollback, and returns how many there were.
			undo := func(t *testing.T, at int) int {
				primary := seedProject(t, way.seed)
				target := filepath.Join(primary, "target")
				if way.alias {
					testutil.FailErr(t, "second name", os.Link(filepath.Join(primary, "first"), target))
				}
				txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "undo", RetainLink: way.retain})
				testutil.FailErr(t, "begin", err)
				testutil.FailErr(t, "land", txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, way.changes, nil))
				operations := 0
				txn.targets.observe = func(string) {
					operations++
					if operations == at {
						if info, err := os.Lstat(target); err == nil && info.IsDir() {
							testutil.FailErr(t, "remove the folder", os.Remove(target))
						}
						saveOver(t, target, "theirs")
					}
				}
				txn.targets.releaseRoots()
				txn.targets.holdRoots()
				err = txn.Rollback(t.Context())
				if at == 0 {
					testutil.FailErr(t, "undo", err)
					return operations
				}
				if body, readErr := os.ReadFile(target); readErr != nil || string(body) != "theirs" {
					t.Errorf("saved before operation %d of %d: target = %q, %v; undo = %v", at, operations, body, readErr, err)
				}
				return operations
			}
			total := undo(t, 0)
			if total == 0 {
				t.Fatal("the undo made no operation")
			}
			for at := 1; at <= total; at++ {
				undo(t, at)
			}
		})
	}
}
