package command

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestFailureLoopRequiresTwoComparableObservations(t *testing.T) {
	exact := sourcesnapshot.Snapshot{
		Quality: sourcesnapshot.CaptureExact, AdmissionMode: sourcesnapshot.AdmissionScope,
		MerkleSHA256: "revision", RootsKey: "root",
	}
	changed, bounded, moving, partial := exact, exact, exact, exact
	lagged := exact
	lagged.ComparisonOnly = true
	changed.MerkleSHA256 = "changed"
	bounded.AdmissionMode = sourcesnapshot.AdmissionScopeBounded
	moving.Quality = sourcesnapshot.CaptureObserved
	partial.RootsKey = ""
	type observation struct {
		name     string
		snapshot sourcesnapshot.Snapshot
		err      error
		known    bool
		missing  bool
	}
	outcomes := []observation{
		{name: "exact", snapshot: exact, known: true},
		{name: "lagged", snapshot: lagged, known: true},
		{name: "changed", snapshot: changed, known: true},
		{name: "bounded", snapshot: bounded},
		{name: "moving", snapshot: moving},
		{name: "partial", snapshot: partial},
		{name: "error", snapshot: exact, err: errors.New("capture failed")},
		{name: "missing", missing: true},
	}
	for _, before := range outcomes {
		for _, after := range outcomes {
			t.Run(before.name+"/"+after.name, func(t *testing.T) {
				tracker := NewCommandFailureTracker()
				current := before
				observe := func() commandSourceIdentity {
					if current.missing {
						return commandSourceReader(t.Context(), tools.ToolContext{}, "root")()
					}
					return failureReader(func() (sourcesnapshot.Snapshot, error) {
						return current.snapshot, current.err
					}, func(id commandSourceIdentity) {
						if current.snapshot.ComparisonOnly {
							t.Fatalf("comparison escaped into receipt: %+v", id)
						}
					})()
				}
				for range 3 {
					attempt, reject := tracker.begin("s", "same", "check", observe)
					if reject != nil {
						t.Fatalf("initial failure refused: %+v", reject)
					}
					tracker.record(attempt, false)
				}
				current = after
				attempt, reject := tracker.begin("s", "same", "check", observe)
				comparable := before.known && after.known
				if comparable && before.snapshot.MerkleSHA256 != after.snapshot.MerkleSHA256 {
					if reject != nil || attempt == nil {
						t.Fatalf("observed repair blocked: %+v", reject)
					}
					tracker.record(attempt, false)
					if tracker.failures["s"].Count != 1 {
						t.Fatal("new context inherited the old streak")
					}
					return
				}
				if attempt != nil || reject == nil || reject.Code != "COMMAND_FAILURE_LOOP" ||
					reject.Data["failure_source_unchanged"] != comparable || reject.Data["count"] != 3 {
					t.Fatalf("unexpected failure decision: attempt=%+v rejection=%#v", attempt, reject)
				}
			})
		}
	}
}
