package sourcesnapshot

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestComparisonSurveysContentWithoutProvenDelivery enforces the systemic
// invariant that every non-quiet SettleStatus in repochange's domain
// [0, repochange.SettleStatusCount) forces a direct confirmed exact comparison,
// preserves identity across watcher activity, and observes changed bytes, while
// SettleQuiet preserves watcher coverage.
func TestComparisonSurveysContentWithoutProvenDelivery(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContentOnLag, Settle: true}
	if req.forComparison(func(string) repochange.SettleStatus { return repochange.SettleQuiet }).Unwatched {
		t.Fatal("settled comparison discarded watcher coverage")
	}
	if repochange.SettleStatusCount <= 1 {
		t.Fatalf("incomplete SettleStatus domain discovery: count=%d", repochange.SettleStatusCount)
	}

	var checked int
	var violations []string
	for status := repochange.SettleStatus(0); status < repochange.SettleStatusCount; status++ {
		if status == repochange.SettleQuiet {
			continue
		}
		checked++
		direct := req.forComparison(func(string) repochange.SettleStatus { return status })
		if !direct.Unwatched {
			violations = append(violations, fmt.Sprintf("status %v: forComparison trusted watcher coverage instead of forcing direct comparison", status))
			continue
		}
		read := func() (Snapshot, bool) {
			before := store.Metrics()
			snap, err := store.Ensure(t.Context(), direct)
			testutil.FailErr(t, "compare source", err)
			if !snap.ComparisonOnly || snap.Quality != CaptureExact || snap.AdmissionMode != AdmissionScope ||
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
	if checked != int(repochange.SettleStatusCount)-1 {
		t.Fatalf("checked %d non-quiet SettleStatus values, want %d", checked, int(repochange.SettleStatusCount)-1)
	}
	if len(violations) > 0 {
		t.Fatalf("non-quiet SettleStatus comparison invariant violations:\n%s", strings.Join(violations, "\n"))
	}
}
