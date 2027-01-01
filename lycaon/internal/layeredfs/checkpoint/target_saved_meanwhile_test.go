//go:build darwin || linux

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every change a landing makes at a file's or link's name, or at a free one, leaves what another
// program saved there after the landing looked.
func TestALandingKeepsWhatIsSavedMeanwhile(t *testing.T) {
	path := func(rel string) layeredfs.QualifiedPath { return layeredfs.QualifiedPath{RootID: "primary", Rel: rel} }
	source := path("source.txt")
	for _, action := range []PlannedActionKind{ActionWriteRegular, ActionDelete, ActionMkdir, ActionReplaceWithDirectory, ActionReplaceDirWithRegular, ActionSymlink, ActionHardLink} {
		for _, before := range []layeredfs.EntryKind{layeredfs.EntryAbsent, layeredfs.EntryRegular, layeredfs.EntrySymlink} {
			if before == layeredfs.EntryAbsent && action == ActionDelete || before != layeredfs.EntryAbsent && action == ActionMkdir {
				continue
			}
			t.Run(string(action)+" over "+string(before), func(t *testing.T) {
				primary := t.TempDir()
				target := filepath.Join(primary, "target")
				testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(primary, "source.txt"), []byte("source"), 0o600))
				switch before {
				case layeredfs.EntryRegular:
					testutil.FailErr(t, "seed target", os.WriteFile(target, []byte("before"), 0o600))
				case layeredfs.EntrySymlink:
					testutil.FailErr(t, "seed target", os.Symlink("before", target))
				}
				txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "meanwhile"})
				testutil.FailErr(t, "begin", err)
				testutil.FailErr(t, "add roots", txn.addRoots(map[string]string{"primary": primary}))
				was, err := txn.captureTarget(path("target"))
				testutil.FailErr(t, "look at target", err)

				other := filepath.Join(t.TempDir(), "other")
				testutil.FailErr(t, "write the other program's file", os.WriteFile(other, []byte("theirs"), 0o600))
				testutil.FailErr(t, "save it", os.Rename(other, target))
				err = txn.targets.applyPlannedChange(PlannedChange{
					Path: path("target"), Action: action, Mode: 0o700, MergedBytes: []byte("ours"), LinkTarget: "ours", HardLinkSource: &source,
				}, was)
				if !errors.Is(err, ErrStalePreviewTargetChanged) {
					t.Fatalf("landing = %v, want a changed target", err)
				}
				body, err := os.ReadFile(target)
				entries, listErr := os.ReadDir(primary)
				if err != nil || listErr != nil || string(body) != "theirs" || len(entries) != 2 {
					t.Fatalf("target = %q, %v, folder holds %v, %v", body, err, entries, listErr)
				}
			})
		}
	}
}

// A landing that removes a name, going ahead or back, is done when another program removed it first.
func TestALandingAcceptsThatANameIsGone(t *testing.T) {
	for _, before := range []layeredfs.EntryKind{layeredfs.EntryRegular, layeredfs.EntrySymlink, layeredfs.EntryDirectory} {
		for _, action := range []PlannedActionKind{ActionDelete, ActionReplaceWithDirectory} {
			t.Run(string(action)+" over "+string(before), func(t *testing.T) {
				primary := t.TempDir()
				target := filepath.Join(primary, "target")
				switch before {
				case layeredfs.EntryRegular:
					testutil.FailErr(t, "seed target", os.WriteFile(target, []byte("before"), 0o600))
				case layeredfs.EntrySymlink:
					testutil.FailErr(t, "seed target", os.Symlink("before", target))
				case layeredfs.EntryDirectory:
					testutil.FailErr(t, "seed target", os.Mkdir(target, 0o700))
				}
				txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "gone"})
				testutil.FailErr(t, "begin", err)
				testutil.FailErr(t, "add roots", txn.addRoots(map[string]string{"primary": primary}))
				path := layeredfs.QualifiedPath{RootID: "primary", Rel: "target"}
				was, err := txn.captureTarget(path)
				testutil.FailErr(t, "look at target", err)
				testutil.FailErr(t, "remove it meanwhile", os.Remove(target))
				testutil.FailErr(t, "land", txn.targets.applyPlannedChange(PlannedChange{Path: path, Action: action, Mode: 0o700}, was))
				info, err := os.Lstat(target)
				if action == ActionDelete && !errors.Is(err, os.ErrNotExist) || action != ActionDelete && (err != nil || !info.IsDir()) {
					t.Fatalf("after the landing the name holds %v, %v", info, err)
				}
			})
		}
	}
}
