package sourcesnapshot

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestComparisonSurveysContentWithoutProvenDelivery(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContentOnLag, Settle: true}
	if req.forComparison(func(string) repochange.SettleStatus { return repochange.SettleQuiet }).Unwatched {
		t.Fatal("settled comparison discarded watcher coverage")
	}
	for _, status := range []repochange.SettleStatus{repochange.SettleUnsettled, repochange.SettleUnproven, repochange.SettleUnwatched} {
		store.settleRoot = func(context.Context, string, time.Duration) repochange.SettleStatus { return status }
		read := func() Snapshot {
			t.Helper()
			before := store.Metrics()
			snap, err := store.Ensure(t.Context(), req)
			testutil.FailErr(t, "compare source", err)
			// Only lagging delivery bars the read from a verification receipt.
			lagging := status != repochange.SettleUnproven
			if snap.ComparisonOnly != lagging || snap.Quality != CaptureExact || snap.AdmissionMode != AdmissionScope ||
				snap.MerkleSHA256 == "" || snap.RootsKey == "" || store.Metrics().ConfirmRuns <= before.ConfirmRuns {
				t.Fatalf("status %v did not yield a confirmed comparison: %+v", status, snap)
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
		writeSource(t, root, "input.go", "package b\n")
		changed := read()
		if changed.MerkleSHA256 == first.MerkleSHA256 || changed.RootsKey != first.RootsKey {
			t.Fatal("direct comparison lost a workspace edit")
		}
	}
}
