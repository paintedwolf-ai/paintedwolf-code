package sourcesnapshot

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A comparison finds every edit whatever the watcher proves, also one that
// restores the file's time. Only lagging or absent delivery bars its read from a
// verification receipt.
func TestComparisonSurveysContentWithoutProvenDelivery(t *testing.T) {
	for _, status := range []repochange.SettleStatus{repochange.SettleQuiet, repochange.SettleUnproven, repochange.SettleUnsettled, repochange.SettleUnwatched} {
		t.Run(fmt.Sprint("status ", status), func(t *testing.T) {
			store := openSnapshotStore(t)
			root := t.TempDir()
			controlWatcher(store, func(string) repochange.SettleStatus { return status })
			req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContentOnLag, Settle: true}
			delivered := status == repochange.SettleQuiet
			read := func() Snapshot {
				t.Helper()
				before := store.Metrics()
				snap, err := store.Ensure(t.Context(), req)
				testutil.FailErr(t, "compare source", err)
				lagging := status == repochange.SettleUnsettled || status == repochange.SettleUnwatched
				if snap.ComparisonOnly != lagging || snap.Quality != CaptureExact || snap.AdmissionMode != AdmissionScope ||
					snap.MerkleSHA256 == "" || snap.RootsKey == "" {
					t.Fatalf("not an exact comparison: %+v", snap)
				}
				if !delivered && store.Metrics().ConfirmRuns <= before.ConfirmRuns {
					t.Fatal("the content was not confirmed by a second read")
				}
				return snap
			}
			writeSource(t, root, "input.go", "package a\n")
			first := read()
			repochange.Notify(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged})
			second := read()
			if first.MerkleSHA256 != second.MerkleSHA256 || first.RootsKey != second.RootsKey {
				t.Fatal("watcher activity changed the comparison identity")
			}
			path := filepath.Join(root, "input.go")
			info, err := os.Stat(path)
			testutil.FailErr(t, "read file time", err)
			writeSource(t, root, "input.go", "package b\n")
			testutil.FailErr(t, "restore file time", os.Chtimes(path, info.ModTime(), info.ModTime()))
			if delivered {
				notifyChange(root, "input.go")
			}
			changed := read()
			if changed.MerkleSHA256 == first.MerkleSHA256 || changed.RootsKey != first.RootsKey {
				t.Fatal("the comparison lost an edit")
			}
		})
	}
}

// One root whose delivery lags bars the whole comparison from a receipt.
func TestALaggingRootBarsTheReceiptOfEveryRoot(t *testing.T) {
	proven, lagging := t.TempDir(), t.TempDir()
	writeSource(t, proven, "a.go", "package a\n")
	writeSource(t, lagging, "b.go", "package b\n")
	for status, barred := range map[repochange.SettleStatus]bool{
		repochange.SettleQuiet: false, repochange.SettleUnproven: false, repochange.SettleUnsettled: true, repochange.SettleUnwatched: true,
	} {
		store := openSnapshotStore(t)
		controlWatcher(store, func(root string) repochange.SettleStatus {
			if root == lagging {
				return status
			}
			return repochange.SettleUnproven
		})
		snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: proven}, {Path: lagging}}, Verify: VerifyContentOnLag, Settle: true})
		testutil.FailErr(t, "compare both roots", err)
		if snap.ComparisonOnly != barred || snap.Quality != CaptureExact || snap.FileCount != 2 {
			t.Errorf("status %v beside an unproven root: %+v, want barred = %t", status, snap, barred)
		}
	}
}
