package workerroster_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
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
