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

func TestReadBeginningBeforeFirstWatchOpeningCarriesEpochZero(t *testing.T) {
	tr := newFreshnessTracker(t, "v-epoch-zero")
	qA := layeredfs.QualifiedPath{RootID: "r1", Rel: "a.go"}

	// Capture epoch before the first watch opening (zero epoch).
	startBoot, startVal := tr.WatchEpochForRoot("r1")
	if startBoot != "" || startVal != 0 {
		t.Fatalf("initial WatchEpochForRoot = (%q, %d), want (\"\", 0)", startBoot, startVal)
	}

	// First watch opening happens while the read is in flight.
	tr.RecordWatchOpening("r1", WatchEpoch{BootID: "boot-1", Value: 1}, "initial")

	// Read completes with its explicitly captured zero epoch.
	obs := tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID:           "v-epoch-zero",
		Path:             qA,
		Layer:            layeredfs.LayerTrunk,
		Kind:             layeredfs.ObserveRead,
		SHA256:           "sha-pre-opening",
		Size:             10,
		WatchEpochBootID: startBoot,
		WatchEpochValue:  startVal,
		HasWatchEpoch:    true,
	})
	if obs.WatchEpoch != (WatchEpoch{}) {
		t.Fatalf("recorded pre-opening epoch = %+v, want zero epoch", obs.WatchEpoch)
	}
	if !obs.Uncertain || obs.Provenance != ProvenanceUncertainOverflow {
		t.Fatalf("read begun before first opening must be marked uncertain, got %+v", obs)
	}

	start := tr.SnapshotScopeGeneration([]string{"r1"})
	binding := tr.BindVerificationReceiptAt("check-epoch-zero", "cp1", []string{"r1"}, start)
	if res := tr.EvaluateReceiptFreshness(binding, "cp1"); !res.Stale || !res.UncertainOverflow {
		t.Fatalf("check relying on epoch-zero read must be stale, got %+v", res)
	}
}

func TestOpenBeforeReplacementAndReadAfterUsesOpeningEpoch(t *testing.T) {
	facts := VisibilityFacts{
		AdapterName:             "fuse-linux",
		UntouchedVisibility:     VisibilityLive,
		SupportsInvalidation:    true,
		AttributionCompleteness: CompletenessComplete,
	}
	fx := newTestFixture(t, facts)
	qpA := layeredfs.QualifiedPath{RootID: "root-a", Rel: "old.txt"}
	writeTrunkInPlace(t, fx.trunkA, "old.txt", []byte("original-content"))

	fx.tracker.RecordWatchOpening("root-a", WatchEpoch{BootID: "boot-1", Value: 1}, "initial")

	// Open handle at epoch 1.
	hid, _, err := fx.core.Open(qpA, layeredfs.OpenReadOnly, 0)
	testutil.FailErr(t, "Open old.txt", err)
	defer func() { _ = fx.core.CloseHandle(hid) }()

	// File is replaced and watch epoch advances to 2 before the handle is read.
	writeTrunkAtomicReplace(t, fx.trunkA, "old.txt", []byte("replaced-content"))
	fx.tracker.RecordWatchOpening("root-a", WatchEpoch{BootID: "boot-1", Value: 2}, "reopen")

	buf := make([]byte, 64)
	n, err := fx.core.ReadHandle(hid, buf, 0)
	testutil.FailErr(t, "ReadHandle old.txt", err)
	if string(buf[:n]) != "original-content" {
		t.Fatalf("ReadHandle = %q, want original-content", string(buf[:n]))
	}

	obs, ok := fx.tracker.LatestObservationForPath(qpA)
	if !ok {
		t.Fatal("missing observation for read handle")
	}
	if obs.WatchEpoch != (WatchEpoch{BootID: "boot-1", Value: 1}) {
		t.Fatalf("read observation epoch = %+v, want opening epoch {boot-1 1}", obs.WatchEpoch)
	}
	if !obs.Uncertain || obs.Provenance != ProvenanceUncertainOverflow {
		t.Fatalf("read of handle opened before watch reopening must be uncertain, got %+v", obs)
	}

	start := fx.tracker.SnapshotScopeGeneration([]string{"root-a"})
	binding := fx.tracker.BindVerificationReceiptAt("check-stale-open", "cp1", []string{"root-a"}, start)
	if res := fx.tracker.EvaluateReceiptFreshness(binding, "cp1"); !res.Stale || !res.UncertainOverflow {
		t.Fatalf("check relying on pre-reopen handle must be stale, got %+v", res)
	}
}

func TestDeletedFileDoesNotPoisonLaterChecksWhileStayingBound(t *testing.T) {
	tr := newFreshnessTracker(t, "v-deleted")
	qA := layeredfs.QualifiedPath{RootID: "r1", Rel: "gone.go"}

	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-deleted", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-1", Size: 10,
	})
	start1 := tr.SnapshotScopeGeneration([]string{"r1"})
	check1 := tr.BindVerificationReceiptAt("check-before-delete", "cp1", []string{"r1"}, start1)

	tr.RecordTrunkChange(TrunkChangeEvent{Path: qA, Kind: TrunkDelete})

	if res := tr.EvaluateReceiptFreshness(check1, "cp1"); !res.Stale || res.StaleReason != StaleReasonObservedDependencyChanged {
		t.Fatalf("check started before deletion must be stale, got %+v", res)
	}

	// A later check started after the deletion sees the deleted state as its start reference.
	start2 := tr.SnapshotScopeGeneration([]string{"r1"})
	check2 := tr.BindVerificationReceiptAt("check-after-delete", "cp1", []string{"r1"}, start2)
	if res := tr.EvaluateReceiptFreshness(check2, "cp1"); res.Stale {
		t.Fatalf("check started after deletion must remain fresh until a later change, got %+v", res)
	}
	bound := false
	for _, obs := range check2.ObservedSources {
		if obs.Path == qA {
			bound = true
			break
		}
	}
	if !bound {
		t.Fatalf("deleted path %+v was dropped from check2.ObservedSources", qA)
	}

	// If the path changes again after check2 started, check2 becomes stale.
	tr.RecordTrunkChange(TrunkChangeEvent{Path: qA, Kind: TrunkCreate, NewSHA256: "sha-2", NewSize: 12})
	if res := tr.EvaluateReceiptFreshness(check2, "cp1"); !res.Stale || res.StaleReason != StaleReasonObservedDependencyChanged {
		t.Fatalf("recreation after check2 start must invalidate check2, got %+v", res)
	}

	// Fixed-visibility views keep the exception and remain stale after prior trunk changes.
	fixedTr, err := NewTracker(TrackerConfig{
		ViewID: "v-fixed",
		Roots:  []layeredfs.RootSpec{{ID: "r1", TrunkPath: t.TempDir()}},
		Facts: VisibilityFacts{
			UntouchedVisibility:     VisibilityFixed,
			AttributionCompleteness: CompletenessComplete,
		},
	})
	testutil.FailErr(t, "NewTracker fixed", err)
	fixedTr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-fixed", Path: qA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveRead, SHA256: "sha-1", Size: 10,
	})
	fixedTr.RecordTrunkChange(TrunkChangeEvent{Path: qA, Kind: TrunkDelete})
	fixedStart := fixedTr.SnapshotScopeGeneration([]string{"r1"})
	fixedBinding := fixedTr.BindVerificationReceiptAt("check-fixed", "cp1", []string{"r1"}, fixedStart)
	if res := fixedTr.EvaluateReceiptFreshness(fixedBinding, "cp1"); !res.Stale {
		t.Fatalf("VisibilityFixed view must remain stale after prior trunk change, got %+v", res)
	}
}

func TestFolderListingInvalidatedWhenEntryCreatedDeletedOrMoved(t *testing.T) {
	tr := newFreshnessTracker(t, "v-folder")
	dirA := layeredfs.QualifiedPath{RootID: "r1", Rel: "dirA"}
	dirB := layeredfs.QualifiedPath{RootID: "r1", Rel: "dirB"}
	fileA := layeredfs.QualifiedPath{RootID: "r1", Rel: "dirA/item.go"}
	fileB := layeredfs.QualifiedPath{RootID: "r1", Rel: "dirB/item.go"}

	// Create inside listed folder invalidates check.
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-folder", Path: dirA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveReadDir,
	})
	start1 := tr.SnapshotScopeGeneration([]string{"r1"})
	check1 := tr.BindVerificationReceiptAt("check-create", "cp1", []string{"r1"}, start1)
	tr.RecordTrunkChange(TrunkChangeEvent{Path: fileA, Kind: TrunkCreate, NewSHA256: "sha-item", NewSize: 8})
	res1 := tr.EvaluateReceiptFreshness(check1, "cp1")
	if !res1.Stale || res1.StaleReason != StaleReasonObservedDependencyChanged {
		t.Fatalf("creating file in listed folder must invalidate check, got %+v", res1)
	}

	// Move between two listed folders invalidates both folders.
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-folder", Path: dirA, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveReadDir,
	})
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-folder", Path: dirB, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveReadDir,
	})
	start2 := tr.SnapshotScopeGeneration([]string{"r1"})
	check2 := tr.BindVerificationReceiptAt("check-move", "cp1", []string{"r1"}, start2)
	prev := fileA
	tr.RecordTrunkChange(TrunkChangeEvent{Path: fileB, PreviousPath: &prev, Kind: TrunkRename})
	res2 := tr.EvaluateReceiptFreshness(check2, "cp1")
	if !res2.Stale || len(res2.InvalidatingPaths) != 2 || res2.InvalidatingPaths[0] != dirA || res2.InvalidatingPaths[1] != dirB {
		t.Fatalf("moving file between listed folders must invalidate both folders, got %+v", res2)
	}

	// Delete inside listed folder invalidates check.
	tr.RecordServerFSObservation(layeredfs.ObservationEvent{
		ViewID: "v-folder", Path: dirB, Layer: layeredfs.LayerTrunk, Kind: layeredfs.ObserveReadDir,
	})
	start3 := tr.SnapshotScopeGeneration([]string{"r1"})
	check3 := tr.BindVerificationReceiptAt("check-delete", "cp1", []string{"r1"}, start3)
	tr.RecordTrunkChange(TrunkChangeEvent{Path: fileB, Kind: TrunkDelete})
	res3 := tr.EvaluateReceiptFreshness(check3, "cp1")
	if !res3.Stale || res3.StaleReason != StaleReasonObservedDependencyChanged {
		t.Fatalf("deleting file in listed folder must invalidate check, got %+v", res3)
	}
}
