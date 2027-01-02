package workerroster_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRosterTracksEarlierUnresolvedCountAndPerResultOps(t *testing.T) {
	f := newFixture(t)
	w := f.worker(t, "builder", "implementer")
	// Round 1: open changes.
	f.admit(t, w, "job-1", api.WorkerStatusRunning)
	f.settle(t, w, "job-1", "cp-1", []string{"a.go"})
	// Round 2: running (unsettled).
	f.admit(t, w, "job-2", api.WorkerStatusRunning)

	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "build roster", err)
	row := rowByName(t, roster, "builder")
	if row.State != api.WorkerStateWorking {
		t.Fatalf("state = %s, want working", row.State)
	}
	if row.EarlierUnresolvedCount != 1 {
		t.Fatalf("EarlierUnresolvedCount = %d, want 1", row.EarlierUnresolvedCount)
	}
	if !slices.Contains(row.ResultOps, workerstate.OpPreview) || !slices.Contains(row.ResultOps, workerstate.OpPromote) {
		t.Fatalf("ResultOps = %v, want preview and promote", row.ResultOps)
	}
	if slices.Contains(row.ResultOps, workerstate.OpReject) || slices.Contains(row.ResultOps, workerstate.OpShelve) {
		t.Fatalf("ResultOps = %v, must not admit reject or shelve while working", row.ResultOps)
	}
	vars := roster.Vars()
	if len(vars) != 1 || vars[0]["earlier_unresolved_count"] != 1 {
		t.Fatalf("vars = %+v, want earlier_unresolved_count=1", vars)
	}
	gotOps, _ := vars[0]["result_ops"].([]string)
	if !slices.Contains(gotOps, "preview") || !slices.Contains(gotOps, "promote") || slices.Contains(gotOps, "reject") || slices.Contains(gotOps, "shelve") {
		t.Fatalf("vars result_ops = %v, want preview/promote without reject/shelve", gotOps)
	}
}

// What was decided about a result counts however many rounds follow it, in the
// whole and in the bounded reading.
func TestEarlierRoundsKeepWhatWasDecidedAboutThem(t *testing.T) {
	f := newFixture(t)
	w := f.worker(t, "builder", "implementer")
	for _, round := range []struct{ job, decided, reason string }{
		{job: "job-1", decided: workerrecords.ChangeRejected}, {job: "job-2", decided: workerrecords.ChangeShelved, reason: "later"}, {job: "job-3"},
		{job: "job-4", decided: workerrecords.ChangeRejected}, {job: "job-5", decided: workerrecords.ChangeRejected},
	} {
		f.admit(t, w, round.job, api.WorkerStatusRunning)
		f.settle(t, w, round.job, "cp-"+round.job, []string{"a.go"})
		if round.decided != "" {
			_, err := f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "decide-" + round.job}, "result-"+round.job, workerrecords.Change{State: round.decided, ShelveReason: round.reason})
			testutil.FailErr(t, "decide "+round.job, err)
		}
	}
	record, err := f.records.Worker(t.Context(), f.coord, w)
	testutil.FailErr(t, "read worker", err)
	whole, err := f.source.Reader.Read(t.Context(), f.coord, record)
	testutil.FailErr(t, "whole reading", err)
	bounded, err := f.source.Reader.ReadBounded(t.Context(), f.coord, record, 5)
	testutil.FailErr(t, "bounded reading", err)
	want := []workerstate.ResultChange{
		workerstate.ResultChangeRejected, workerstate.ResultChangeShelved, workerstate.ResultChangeOpen,
		workerstate.ResultChangeRejected, workerstate.ResultChangeRejected,
	}
	for name, snap := range map[string]workerops.Snapshot{"whole": whole, "bounded": bounded} {
		var got []workerstate.ResultChange
		for _, round := range snap.Rounds {
			got = append(got, snap.RoundChange(round))
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s changes = %v, want %v", name, got, want)
		}
	}
	roster, err := f.source.Build(t.Context(), "coord")
	testutil.FailErr(t, "build roster", err)
	if n := rowByName(t, roster, "builder").EarlierUnresolvedCount; n != 2 {
		t.Errorf("earlier unresolved = %d, want the shelved and the open one", n)
	}
}
