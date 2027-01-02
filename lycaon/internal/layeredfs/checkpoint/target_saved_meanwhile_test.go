//go:build darwin || linux

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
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

// Landing a file over a recorded folder, or removing/replacing a folder after
// another program saved or edited a file inside it, must leave the folder and
// that save intact.
func TestALandingKeepsWhatIsSavedInsideAFolderMeanwhile(t *testing.T) {
	path := func(rel string) layeredfs.QualifiedPath { return layeredfs.QualifiedPath{RootID: "primary", Rel: rel} }
	source := path("source.txt")

	t.Run("write regular over recorded folder refuses without removing it", func(t *testing.T) {
		primary := t.TempDir()
		target := filepath.Join(primary, "target")
		inside := filepath.Join(target, "saved.txt")
		testutil.FailErr(t, "mkdir target", os.Mkdir(target, 0o700))
		testutil.FailErr(t, "seed inside", os.WriteFile(inside, []byte("keep me"), 0o600))
		txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "write-over-dir"})
		testutil.FailErr(t, "begin", err)
		testutil.FailErr(t, "add roots", txn.addRoots(map[string]string{"primary": primary}))
		was, err := txn.captureTarget(path("target"))
		testutil.FailErr(t, "look at target", err)

		err = txn.targets.applyPlannedChange(PlannedChange{
			Path: path("target"), Action: ActionWriteRegular, Mode: 0o600, MergedBytes: []byte("ours"),
		}, was)
		if err == nil {
			t.Fatal("landing ActionWriteRegular over a directory succeeded, want error")
		}
		got, readErr := os.ReadFile(inside)
		if readErr != nil || string(got) != "keep me" {
			t.Fatalf("file inside folder = %q, %v, want %q", got, readErr, "keep me")
		}
	})

	for _, action := range []PlannedActionKind{ActionDelete, ActionReplaceDirWithRegular, ActionSymlink, ActionHardLink} {
		for _, changeKind := range []string{"new file inside", "edited file inside", "folder replaced by file"} {
			t.Run(string(action)+"/"+changeKind, func(t *testing.T) {
				primary := t.TempDir()
				target := filepath.Join(primary, "target")
				existing := filepath.Join(target, "existing.txt")
				saved := filepath.Join(target, "saved.txt")
				testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(primary, "source.txt"), []byte("source"), 0o600))
				testutil.FailErr(t, "mkdir target", os.Mkdir(target, 0o700))
				testutil.FailErr(t, "seed existing", os.WriteFile(existing, []byte("before"), 0o600))

				txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "dir-meanwhile"})
				testutil.FailErr(t, "begin", err)
				change := PlannedChange{
					Path: path("target"), Action: action, Mode: 0o600, MergedBytes: []byte("ours"), LinkTarget: "ours", HardLinkSource: &source,
				}
				err = txn.ApplyChanges(t.Context(), map[string]string{"primary": primary}, []PlannedChange{change}, func() error {
					switch changeKind {
					case "new file inside":
						return os.WriteFile(saved, []byte("theirs"), 0o600)
					case "edited file inside":
						return os.WriteFile(existing, []byte("theirs"), 0o600)
					case "folder replaced by file":
						if err := os.RemoveAll(target); err != nil {
							return err
						}
						return os.WriteFile(target, []byte("theirs"), 0o600)
					}
					return nil
				})
				if !errors.Is(err, ErrStalePreviewTargetChanged) {
					t.Fatalf("ApplyChanges = %v, want ErrStalePreviewTargetChanged", err)
				}
				var checkPath string
				switch changeKind {
				case "new file inside":
					checkPath = saved
				case "edited file inside":
					checkPath = existing
				case "folder replaced by file":
					checkPath = target
				}
				got, readErr := os.ReadFile(checkPath)
				if readErr != nil || string(got) != "theirs" {
					t.Fatalf("saved file %s = %q, %v, want %q", checkPath, got, readErr, "theirs")
				}
			})
		}
	}
}

// Rolling back a regular file by hard link (from a retained inode slot or a
// surviving peer) must compare the target and keep what another program saved
// there meanwhile.
func TestRollbackByHardLinkKeepsWhatIsSavedMeanwhile(t *testing.T) {
	primary := t.TempDir()
	target := filepath.Join(primary, "target.txt")
	peer := filepath.Join(primary, "peer.txt")
	testutil.FailErr(t, "seed target", os.WriteFile(target, []byte("before"), 0o600))
	testutil.FailErr(t, "seed peer", os.Link(target, peer))

	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "rollback-hardlink"})
	testutil.FailErr(t, "begin", err)
	testutil.FailErr(t, "add roots", txn.addRoots(map[string]string{"primary": primary}))
	qp := layeredfs.QualifiedPath{RootID: "primary", Rel: "target.txt"}
	current, err := txn.captureTarget(qp)
	testutil.FailErr(t, "capture target", err)

	other := filepath.Join(t.TempDir(), "other")
	testutil.FailErr(t, "write theirs", os.WriteFile(other, []byte("theirs"), 0o600))
	testutil.FailErr(t, "save theirs", os.Rename(other, target))

	root, err := txn.targets.openTargetRoot("primary")
	testutil.FailErr(t, "open root", err)
	defer func() { _ = root.Close() }()

	err = txn.restoreHardLink(root, qp, fseffect.Location{Root: primary, Rel: "peer.txt"}, current)
	if !errors.Is(err, ErrStalePreviewTargetChanged) {
		t.Fatalf("restoreHardLink = %v, want ErrStalePreviewTargetChanged", err)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil || string(got) != "theirs" {
		t.Fatalf("target = %q, %v, want %q", got, readErr, "theirs")
	}
}
