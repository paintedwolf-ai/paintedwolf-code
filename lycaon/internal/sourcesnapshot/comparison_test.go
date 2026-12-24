package sourcesnapshot

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
)

// TestComparisonSurveysContentWithoutProvenDelivery enforces the systemic
// invariant that every non-quiet SettleStatus compares through a confirmed exact read,
// preserves identity across watcher activity, and observes changed bytes. Only
// lagging or absent delivery bars that read from a verification receipt.
func TestComparisonSurveysContentWithoutProvenDelivery(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContentOnLag, Settle: true}
	statuses, err := enumvalues.Of[repochange.SettleStatus]()
	testutil.FailErr(t, "enumerate SettleStatus", err)

	withoutReceipt := []repochange.SettleStatus{repochange.SettleUnsettled, repochange.SettleUnwatched}
	var violations []string
	for _, status := range statuses {
		if status == repochange.SettleQuiet {
			continue
		}
		store.settleRoot = func(context.Context, string, time.Duration) repochange.SettleStatus { return status }
		read := func() (Snapshot, bool) {
			before := store.Metrics()
			snap, err := store.Ensure(t.Context(), req)
			testutil.FailErr(t, "compare source", err)
			if snap.ComparisonOnly != slices.Contains(withoutReceipt, status) || snap.Quality != CaptureExact || snap.AdmissionMode != AdmissionScope ||
				snap.MerkleSHA256 == "" || snap.RootsKey == "" || store.Metrics().ConfirmRuns <= before.ConfirmRuns {
				violations = append(violations, fmt.Sprintf("status %v: did not yield a confirmed exact comparison: %+v", status, snap))
				return Snapshot{}, false
			}
			return snap, true
		}
		writeSource(t, root, "input.go", "package a\n")
		first, ok := read()
		if !ok {
			continue
		}
		repochange.Notify(t.Context(), repochange.Event{ProjectDir: root, Kind: repochange.WorktreeChanged})
		second, ok := read()
		if !ok {
			continue
		}
		if first.MerkleSHA256 != second.MerkleSHA256 || first.RootsKey != second.RootsKey {
			violations = append(violations, fmt.Sprintf("status %v: watcher activity changed comparison identity", status))
			continue
		}
		writeSource(t, root, "input.go", "package b\n")
		changed, ok := read()
		if !ok {
			continue
		}
		if changed.MerkleSHA256 == first.MerkleSHA256 || changed.RootsKey != first.RootsKey {
			violations = append(violations, fmt.Sprintf("status %v: direct comparison lost a workspace edit", status))
		}
	}
	if len(violations) > 0 {
		t.Fatalf("non-quiet SettleStatus comparison invariant violations:\n%s", strings.Join(violations, "\n"))
	}
}
