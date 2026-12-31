//go:build linux || darwin

package checkpoint

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

// What the project's permissions keep from being read holds up only the change to that place: other
// changes land, and the place itself stays as it is.
func TestUnreadableTargetHoldsUpOnlyItsOwnChange(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	primary := seedProject(t, map[string]string{"shut": "base", "free": "base"})
	shut := filepath.Join(primary, "shut")
	promoter, preview := previewAfterLinking(t, primary, []workerEdit{{"shut", "worker"}, {"free", "worker"}}, func() {
		testutil.FailErr(t, "shut file", os.Chmod(shut, 0))
	})
	if len(preview.Conflicts) != 1 || preview.Conflicts[0].Path != inPrimary("shut") || preview.Conflicts[0].Kind != ConflictUnreadableTarget {
		t.Fatalf("conflicts = %+v", preview.Conflicts)
	}
	preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "cp-linked", Resolutions: map[layeredfs.QualifiedPath]ConflictResolution{
		inPrimary("shut"): {Choice: ResolutionKeepTarget},
	}})
	testutil.FailErr(t, "preview with a choice", err)
	txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "beside"})
	testutil.FailErr(t, "begin", err)
	_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview})
	testutil.FailErr(t, "apply", err)
	testutil.FailErr(t, "finish", FinishLanding(t.Context(), txn, preview))
	testutil.FailErr(t, "commit", txn.Commit())

	info, err := os.Lstat(shut)
	if err != nil || info.Mode().Perm() != 0 {
		t.Fatalf("shut file = %v, %v", info, err)
	}
	testutil.FailErr(t, "open file", os.Chmod(shut, 0o600))
	for rel, want := range map[string]string{"shut": "base", "free": "worker"} {
		if body, err := os.ReadFile(filepath.Join(primary, rel)); err != nil || string(body) != want {
			t.Fatalf("%s = %q, %v; want %q", rel, body, err, want)
		}
	}
}

// Whether an earlier result still stands is not known where the project cannot be read, so it does
// not count as taken back, and the results after it can still be checked.
func TestUnreadableTargetIsNotTakenBack(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	for name, closed := range map[string]string{"file": "folder/a", "folder": "folder", "folder above": "."} {
		t.Run(name, func(t *testing.T) {
			primary := seedProject(t, map[string]string{"top/folder/a": "landed"})
			path := inPrimary("top/folder/a")
			landed := ManifestEntry{
				Path: path, Kind: layeredfs.EntryRegular,
				Base:  layeredfs.BaseCapture{Path: path, Kind: layeredfs.EntryAbsent},
				Final: layeredfs.ChangeFinalAttr{Mode: 0o640, Size: 6, SHA256: sha256Hex([]byte("landed"))},
			}
			full := filepath.Join(primary, "top", closed)
			testutil.FailErr(t, "close", os.Chmod(full, 0))
			t.Cleanup(func() { _ = os.Chmod(full, 0o700) })
			store, err := NewStore(t.TempDir())
			testutil.FailErr(t, "new store", err)
			promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: map[string]string{"primary": primary}, PrimaryRoot: "primary"})
			testutil.FailErr(t, "new promoter", err)
			undone, observed, err := promoter.ObserveUndonePathHistory([][]ManifestEntry{{landed}})
			testutil.FailErr(t, "observe", err)
			if len(undone) != 0 {
				t.Fatalf("taken back: %+v", undone)
			}
			preview := &PromotionPreview{TargetObservations: observed}
			testutil.FailErr(t, "unchanged project", promoter.RevalidatePreviewTargets(preview))
			testutil.FailErr(t, "open", os.Chmod(full, 0o700))
			if err := promoter.RevalidatePreviewTargets(preview); err == nil {
				t.Fatal("a target that became readable passed as unchanged")
			}
		})
	}
}
