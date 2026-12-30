package observation

import (
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newFreshnessTracker(t *testing.T, viewID string) *Tracker {
	t.Helper()
	tr, err := NewTracker(TrackerConfig{
		ViewID: viewID,
		Roots:  []layeredfs.RootSpec{{ID: "r1", TrunkPath: t.TempDir()}},
		Facts: VisibilityFacts{
			UntouchedVisibility:     VisibilityLive,
			AttributionCompleteness: CompletenessComplete,
			SupportsInvalidation:    true,
		},
	})
	testutil.FailErr(t, "NewTracker", err)
	return tr
}

func TestNewCheckUsesPresentObservationsWhileEarlierCheckKeepsStaleOnes(t *testing.T) {
	tr := newFreshnessTracker(t, "v-fresh")

	qA := layeredfs.QualifiedPath{RootID: "r1", Rel: "a.go"}
	qB := layeredfs.QualifiedPath{RootID: "r1", Rel: "b.go"}

	// Read a.go and b.go, bind check 1, then trigger watcher overflow.
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-fresh", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-a-1", Size: 10,
	})
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-fresh", Path: qB, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-b-1", Size: 10,
	})
	start1 := tr.SnapshotScopeGeneration([]string{"r1"})
	oldBinding := tr.BindVerificationReceiptAt("check-old", "cp1", []string{"r1"}, start1)

	tr.RecordWatcherOverflow("r1", "overflow_between_checks")

	// Re-read ONLY a.go (do not repeat b.go): b.go must not be dropped, so check 2 is still stale.
	start2 := tr.SnapshotScopeGeneration([]string{"r1"})
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-fresh", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-a-2", Size: 10,
	})
	partialBinding := tr.BindVerificationReceiptAt("check-partial", "cp1", []string{"r1"}, start2)
	if res := tr.EvaluateReceiptFreshness(partialBinding, "cp1"); !res.Stale {
		t.Fatalf("check without re-reading b.go must remain stale, got %+v", res)
	}

	// Now re-read b.go cleanly as well: new check 3 must be fresh, while check 1 stays stale.
	start3 := tr.SnapshotScopeGeneration([]string{"r1"})
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-fresh", Path: qB, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-b-2", Size: 10,
	})
	newBinding := tr.BindVerificationReceiptAt("check-new", "cp1", []string{"r1"}, start3)
	if res := tr.EvaluateReceiptFreshness(newBinding, "cp1"); res.Stale {
		t.Fatalf("new check after full re-read must be fresh, got %+v", res)
	}
	if res := tr.EvaluateReceiptFreshness(oldBinding, "cp1"); !res.Stale || res.StaleReason != StaleReasonWatcherOverflowUncertain {
		t.Fatalf("earlier check must remain stale after overflow, got %+v", res)
	}
}

func TestCheckWithoutAnyReadFreshUntilOverflowOrAdvance(t *testing.T) {
	tr := newFreshnessTracker(t, "v-noread")

	startClean := tr.SnapshotScopeGeneration([]string{"r1"})
	cleanBinding := tr.BindVerificationReceiptAt("check-clean", "cp1", []string{"r1"}, startClean)
	if res := tr.EvaluateReceiptFreshness(cleanBinding, "cp1"); res.Stale {
		t.Fatalf("check without reads and without overflow must be fresh, got %+v", res)
	}

	startOverflow := tr.SnapshotScopeGeneration([]string{"r1"})
	tr.RecordWatcherOverflow("r1", "overflow_during_noread_check")
	overflowBinding := tr.BindVerificationReceiptAt("check-overflow", "cp1", []string{"r1"}, startOverflow)
	if res := tr.EvaluateReceiptFreshness(overflowBinding, "cp1"); !res.Stale || !res.UncertainOverflow {
		t.Fatalf("check without reads during overflow must be stale, got %+v", res)
	}
}

func TestReadBeginningBeforeNewOpeningKeepsEarlierWatchEpoch(t *testing.T) {
	tr := newFreshnessTracker(t, "v-epoch")
	qA := layeredfs.QualifiedPath{RootID: "r1", Rel: "a.go"}

	// Seed initial watch epoch (boot-1, 1) and capture it when the read begins.
	tr.RecordWatchOpening("r1", WatchEpoch{BootID: "boot-1", Value: 1}, "initial")
	startBoot, startVal := tr.WatchEpochForRoot("r1")
	if startBoot != "boot-1" || startVal != 1 {
		t.Fatalf("WatchEpochForRoot = (%q, %d), want (boot-1, 1)", startBoot, startVal)
	}

	// While the read is in flight, a new watch opening advances the epoch to (boot-1, 2).
	tr.RecordWatchOpening("r1", WatchEpoch{BootID: "boot-1", Value: 2}, "reopen")

	// Now the in-flight read completes and is recorded with its start epoch.
	obs := tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID:           "v-epoch",
		Path:             qA,
		Layer:            layeredfs.LayerTrunk,
		Kind:             layeredfs.ObserveRead,
		SHA256:           "sha-inflight",
		Size:             12,
		WatchEpochBootID: startBoot,
		WatchEpochValue:  startVal,
	})
	if obs.WatchEpoch != (WatchEpoch{BootID: "boot-1", Value: 1}) {
		t.Fatalf("recorded read epoch = %+v, want {boot-1 1}", obs.WatchEpoch)
	}
	if !obs.Uncertain || obs.Provenance != ProvenanceUncertainOverflow {
		t.Fatalf("read begun before new opening must be marked uncertain, got %+v", obs)
	}

	startCheck := tr.SnapshotScopeGeneration([]string{"r1"})
	binding := tr.BindVerificationReceiptAt("check-after-inflight", "cp1", []string{"r1"}, startCheck)
	if res := tr.EvaluateReceiptFreshness(binding, "cp1"); !res.Stale || !res.UncertainOverflow {
		t.Fatalf("check relying on pre-opening read must be stale, got %+v", res)
	}
}

func TestBindVerificationReceiptAtDetectsMidCheckTrunkChangeDespiteReread(t *testing.T) {
	tr := newFreshnessTracker(t, "v-midcheck-change")
	qA := layeredfs.QualifiedPath{RootID: "r1", Rel: "a.go"}

	// Read, start, change same file, re-read same file, end -> stale.
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-midcheck-change", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-a-1", Size: 10,
	})
	start := tr.SnapshotScopeGeneration([]string{"r1"})
	tr.RecordTrunkChange(TrunkChangeEvent{
		Path: qA, Kind: TrunkWriteInPlace, NewSHA256: "sha-a-2", NewSize: 12,
	})
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-midcheck-change", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-a-2", Size: 12,
	})
	binding := tr.BindVerificationReceiptAt("check-changed-during", "cp1", []string{"r1"}, start)
	res := tr.EvaluateReceiptFreshness(binding, "cp1")
	if !res.Stale || res.StaleReason != StaleReasonObservedDependencyChanged {
		t.Fatalf("change to bound file between start and end must invalidate binding even after reread, got %+v", res)
	}
	if len(res.InvalidatingPaths) != 1 || res.InvalidatingPaths[0] != qA {
		t.Fatalf("InvalidatingPaths = %+v, want [%+v]", res.InvalidatingPaths, qA)
	}
}

func TestBindVerificationReceiptAtKeepsValidWhenUnrelatedFileChangesBeforeReread(t *testing.T) {
	tr := newFreshnessTracker(t, "v-midcheck-other")
	qA := layeredfs.QualifiedPath{RootID: "r1", Rel: "a.go"}
	qB := layeredfs.QualifiedPath{RootID: "r1", Rel: "b.go"}

	// Read a.go, start, change b.go, re-read a.go, end -> valid.
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-midcheck-other", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-a-1", Size: 10,
	})
	start := tr.SnapshotScopeGeneration([]string{"r1"})
	tr.RecordTrunkChange(TrunkChangeEvent{
		Path: qB, Kind: TrunkWriteInPlace, NewSHA256: "sha-b-2", NewSize: 12,
	})
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-midcheck-other", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-a-1", Size: 10,
	})
	binding := tr.BindVerificationReceiptAt("check-other-changed", "cp1", []string{"r1"}, start)
	res := tr.EvaluateReceiptFreshness(binding, "cp1")
	if res.Stale {
		t.Fatalf("change to unrelated file must not invalidate reread of unchanged file, got %+v", res)
	}
}
