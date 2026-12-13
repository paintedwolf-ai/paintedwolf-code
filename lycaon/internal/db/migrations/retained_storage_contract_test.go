package migrations

import (
	"bytes"
	"database/sql"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRetainedStorageAdmissionRequiresReviewedAndMeasuredRoute(t *testing.T) {
	plan := retainedStorageContractPlan(t)
	if !plan.reviewedRetainedRoute() {
		t.Fatal("registered route no longer matches the reviewed storage proof")
	}
	if plan.BoundedRetainedStorage() {
		t.Fatal("unmeasured route received bounded storage admission")
	}
	plan.retainedStoragePrepared = true
	plan.scratchBytes = 12345
	if !plan.BoundedRetainedStorage() {
		t.Fatal("measured reviewed route lost bounded storage admission")
	}
	again, err := plan.PrepareRetainedStorage(t.Context(), nil)
	testutil.FailErr(t, "reuse measured storage bound", err)
	if !again.BoundedRetainedStorage() || again.ScratchBytes() != 12345 {
		t.Fatal("repeated preparation changed the measured resource reservation")
	}
}

func TestRetainedStorageFallsBackForChangedRoute(t *testing.T) {
	changes := map[string]func(*Plan){
		"future step":      func(p *Plan) { p.steps = append(p.steps, Step{ID: "future-migration"}) },
		"missing step":     func(p *Plan) { p.steps = p.steps[:len(p.steps)-1] },
		"different source": func(p *Plan) { p.Source.Shape = strings.Repeat("0", 64) },
		"future revision":  func(p *Plan) { p.Target.Revision++ },
		"different target": func(p *Plan) { p.Target.Shape = strings.Repeat("0", 64) },
		"no retained copy": func(p *Plan) { p.steps[0].RetainedCopy = nil },
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			plan := retainedStorageContractPlan(t)
			change(&plan)
			assertRetainedStorageFallback(t, plan)
		})
	}
	t.Run("different step", func(t *testing.T) {
		plan := retainedStorageContractPlan(t)
		plan.steps[0].ID += "-changed"
		assertRetainedStorageFallback(t, plan)
	})
}

func assertRetainedStorageFallback(t *testing.T, plan Plan) {
	t.Helper()
	if plan.reviewedRetainedRoute() {
		t.Fatal("changed route retained the reviewed resource proof")
	}
	prepared, err := plan.PrepareRetainedStorage(t.Context(), nil)
	testutil.FailErr(t, "preserve conservative route without measuring", err)
	if prepared.BoundedRetainedStorage() {
		t.Fatal("unknown route received bounded storage admission")
	}
	plan.retainedStoragePrepared = true
	if plan.BoundedRetainedStorage() {
		t.Fatal("stale preparation flag admitted a changed route")
	}
}

func retainedStorageContractPlan(t *testing.T) Plan {
	t.Helper()
	source := Baseline{Revision: 4, Shape: strings.Repeat("4", 64)}
	target := Baseline{Revision: 5, Shape: strings.Repeat("5", 64)}
	step := Revision5()
	step.From, step.To = source, target
	return Plan{Source: source, Target: target, steps: []Step{step}}
}

func TestSessionEntrySlotsEstimateChargesBothRewrittenTrees(t *testing.T) {
	store, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fixture.db"))
	testutil.FailErr(t, "open write estimate fixture", err)
	defer func() { _ = store.Close() }()
	_, err = store.ExecContext(t.Context(), "CREATE TABLE session_entries (payload BLOB); CREATE TABLE model_outputs (payload BLOB)")
	testutil.FailErr(t, "create affected trees", err)
	measure := func() uint64 {
		estimate, err := SessionEntrySlots().Writes(t.Context(), store, 0)
		testutil.FailErr(t, "measure session slot rebuild", err)
		return estimate
	}
	last := measure()
	for _, table := range []string{"session_entries", "model_outputs"} {
		_, err = store.ExecContext(t.Context(), "INSERT INTO "+table+" VALUES(zeroblob(65536))")
		testutil.FailErr(t, "grow affected tree", err)
		next := measure()
		if next <= last {
			t.Fatalf("growing %s left the write estimate at %d (before %d)", table, next, last)
		}
		last = next
	}
}

func TestRetainedStorageCoversSessionEntrySlotsRoute(t *testing.T) {
	source := ComposedRecoveryFormatSource()
	rev5 := Revision5(source)
	reg, err := New(source, []Baseline{rev5.From}, []Step{rev5})
	testutil.FailErr(t, "build revision-5 registry", err)
	reg, err = reg.WithSessionEntrySlots(sessionEntrySlotsStep.To)
	testutil.FailErr(t, "register session entry slots format", err)
	plan, err := reg.Plan(rev5.From)
	testutil.FailErr(t, "plan 10-step retained route", err)
	if len(plan.steps) != 10 {
		t.Fatalf("plan steps = %d, want 10", len(plan.steps))
	}
	if !plan.reviewedRetainedRoute() {
		t.Fatal("10-step session entry slots route failed reviewedRetainedRoute")
	}
	tampered := plan
	tampered.steps = append([]Step(nil), plan.steps...)
	tampered.steps[9].Checksum = strings.Repeat("0", 64)
	assertRetainedStorageFallback(t, tampered)
}

func TestRetainedStorageCoversDeclaredVocabularyListsRoute(t *testing.T) {
	source := ComposedRecoveryFormatSource()
	rev5 := Revision5(source)
	reg, err := New(source, []Baseline{rev5.From}, []Step{rev5})
	testutil.FailErr(t, "build revision-5 registry", err)
	reg, err = reg.WithDeclaredVocabularyLists(declaredVocabularyListsStep.To)
	testutil.FailErr(t, "register declared vocabulary lists format", err)
	plan, err := reg.Plan(rev5.From)
	testutil.FailErr(t, "plan 11-step retained route", err)
	if len(plan.steps) != 11 {
		t.Fatalf("plan steps = %d, want 11", len(plan.steps))
	}
	if !plan.reviewedRetainedRoute() {
		t.Fatal("11-step declared vocabulary lists route failed reviewedRetainedRoute")
	}
	tampered := plan
	tampered.steps = append([]Step(nil), plan.steps...)
	tampered.steps[10].Checksum = strings.Repeat("0", 64)
	assertRetainedStorageFallback(t, tampered)
}

func TestRetainedSorterBudgetCoversMergeFanoutBoundaries(t *testing.T) {
	// Every record fits within the declared largest-record bound. These inputs
	// reach the row-count ceiling on runs, on either side of two merge levels.
	for _, tc := range []struct {
		name          string
		records, rows uint64
		wantWindows   uint64
	}{
		{name: "one full merge", records: 8 << 20, rows: 16, wantWindows: 2},
		{name: "second merge group", records: 8 << 20, rows: 17, wantWindows: 4},
		{name: "two full levels", records: 256 << 20, rows: 256, wantWindows: 18},
		{name: "third merge level", records: 256 << 20, rows: 257, wantWindows: 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := sorterStorageBytes(tc.records, tc.rows, 1<<20, 4096)
			testutil.FailErr(t, "bound merge fanout", err)
			// Each oversized-record window includes the record's varint allowance.
			want := tc.records + 18*tc.rows + tc.wantWindows*((1<<20)+18) + (64 << 20)
			if got != want {
				t.Fatalf("sorter budget=%d, want %d for %d merge windows", got, want, tc.wantWindows)
			}
		})
	}
}

func TestRetainedSorterBudgetIncludesPageSizedMergeWindows(t *testing.T) {
	for _, tc := range []struct {
		pageBytes, wantWindow uint64
	}{
		{pageBytes: 512, wantWindow: 1024000},
		{pageBytes: 4096, wantWindow: 1024000},
		{pageBytes: 65536, wantWindow: 8192000},
	} {
		got, err := sorterStorageBytes(32, 1, 32, tc.pageBytes)
		testutil.FailErr(t, "bound page-sized merge window", err)
		want := uint64(32+18+(64<<20)) + tc.wantWindow
		if got != want {
			t.Fatalf("page size %d: sorter budget=%d, want %d", tc.pageBytes, got, want)
		}
	}
}

func TestRetainedSorterBudgetIncludesAlignedListRecords(t *testing.T) {
	// ROUND8(nVal + 16) can add seven bytes per record. At this boundary,
	// omitting alignment undercounts runs and drops an entire merge group.
	got, err := sorterStorageBytes(6192000, 100000, 128, 4096)
	testutil.FailErr(t, "bound aligned sorter records", err)
	const want = 79196864
	if got != want {
		t.Fatalf("aligned sorter budget=%d, want %d", got, want)
	}
}

func TestRetainedSorterBudgetRejectsMergeAndFinalSumOverflow(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		records, rows, largest uint64
	}{
		{name: "merge windows", records: 8 << 20, rows: 17, largest: math.MaxUint64 / 3},
		{name: "final reserve", records: math.MaxUint64 - (64 << 20), rows: 0, largest: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := sorterStorageBytes(tc.records, tc.rows, tc.largest, 4096); err == nil {
				t.Fatal("accepted an overflowing scratch reservation")
			}
		})
	}
}

func TestRetainedStorageIncludesReceiptIndexRebuilds(t *testing.T) {
	if !retainedRouteTree("turn_load_receipts") {
		t.Fatal("receipt tree omitted from retained inventory")
	}
	empty, err := retainedRouteSortBytes(map[string]retainedTree{}, 4096)
	testutil.FailErr(t, "measure empty route", err)
	populated, err := retainedRouteSortBytes(map[string]retainedTree{
		"turn_load_receipts": {cells: 1000000, bytes: 128 << 20, record: 1024},
	}, 4096)
	testutil.FailErr(t, "measure receipt index rebuilds", err)
	if populated <= empty {
		t.Fatalf("receipt rows did not increase sort reservation: %d <= %d", populated, empty)
	}
}

func TestRetainedStorageCoversNoteCarrierRoute(t *testing.T) {
	plan := retainedStorageContractPlan(t)
	if !plan.reviewedRetainedRoute() || !bytes.Contains(plan.steps[0].Source, NoteCarrier().Source) {
		t.Fatal("released revision 4 must reach note carrier storage through the measured revision 5 step")
	}
}
