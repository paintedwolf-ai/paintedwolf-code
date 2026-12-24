package workerlane_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type fakeState struct {
	unsettled map[string]bool
	recovery  bool
	holders   bool
	origin    workspace.BranchOrigin
}

func (s fakeState) PromotionUnsettled(_ context.Context, jobID string) (bool, error) {
	return s.unsettled[jobID], nil
}

func (s fakeState) Readiness(context.Context, string) (bool, bool, error) {
	return s.recovery, s.holders, nil
}

func (s fakeState) Origin(context.Context, string) (workspace.BranchOrigin, error) {
	return s.origin, nil
}

func (f *roundFixture) facts(t *testing.T, state fakeState, a workerlane.Assignment) workerlane.Facts {
	t.Helper()
	facts, err := f.lanes.FactsFor(t.Context(), state, fakeCheckpoints{"cp-job-1": true, "cp-job-2": true}, f.actor, f.workerID, a)
	testutil.FailErr(t, "facts", err)
	return facts
}

func TestFactsFollowTheLastResult(t *testing.T) {
	f := newRoundFixture(t)
	write := workerlane.Assignment{Write: true}
	if got := workerlane.Select(f.facts(t, fakeState{}, write)); got.Action != workerlane.ActionKeep {
		t.Fatalf("after a delivered result = %+v", got)
	}
	if got := f.facts(t, fakeState{recovery: true}, write); !got.RecoveryRequired {
		t.Fatalf("recovery fact lost: %+v", got)
	}
	if got := f.facts(t, fakeState{unsettled: map[string]bool{"job-1": true}}, write); !got.PromotionUnsettled {
		t.Fatalf("pending landing lost: %+v", got)
	}

	// A second result is rejected without its reset running: the next round
	// resets to the first result's checkpoint.
	f.round(t, "job-2", "result-2", "cp-job-2")
	_, err := f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "reject-2"}, "result-2", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject", err)
	got := f.facts(t, fakeState{}, write)
	if got.LastChange != workerlane.ChangeRejected || got.PriorCheckpoint != "cp-job-1" {
		t.Fatalf("after a rejection = %+v", got)
	}
	if sel := workerlane.Select(got); sel.Action != workerlane.ActionReset || sel.FromCheckpoint != "cp-job-1" {
		t.Fatalf("selection = %+v", sel)
	}

	// The reset runs, and the round on it is rejected too: the first result
	// is still pending, so the lane returns to it again.
	_, err = f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "reset-2"}, WorkerID: f.workerID, Facts: got})
	testutil.FailErr(t, "reset", err)
	if after := f.facts(t, fakeState{}, write); workerlane.Select(after).Action != workerlane.ActionKeep {
		t.Fatalf("a reset lane was reset again: %+v", after)
	}
	f.round(t, "job-3", "result-3", "cp-job-3")
	_, err = f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "reject-3"}, "result-3", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject again", err)
	if sel := workerlane.Select(f.facts(t, fakeState{}, write)); sel.Action != workerlane.ActionReset || sel.FromCheckpoint != "cp-job-1" {
		t.Fatalf("second rejection = %+v, want a reset to cp-job-1", sel)
	}
}

func TestFactsAfterALandingThatRefreshed(t *testing.T) {
	f := newRoundFixture(t)
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('landed-job-1', 'job-1', '/repo', '2026-11-12T00:00:00Z')`)
	testutil.FailErr(t, "landing receipt", err)
	_, err = f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "land"}, "result-1", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "landed-job-1"})
	testutil.FailErr(t, "land", err)
	landed := f.facts(t, fakeState{}, workerlane.Assignment{Write: true})
	if sel := workerlane.Select(landed); sel.Action != workerlane.ActionRefresh || landed.LastResultID != "result-1" {
		t.Fatalf("after landing = %+v, selection %+v", landed, sel)
	}
	_, err = f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "refresh"}, WorkerID: f.workerID, Facts: landed})
	testutil.FailErr(t, "refresh", err)
	// A later round without changes leaves the refreshed lane decided.
	f.round(t, "job-2", "result-2", "")
	got := f.facts(t, fakeState{}, workerlane.Assignment{Write: true})
	if got.LastChange != workerlane.ChangeLanded || !got.RefreshDone {
		t.Fatalf("after landing = %+v", got)
	}
	if sel := workerlane.Select(got); sel.Action != workerlane.ActionKeep {
		t.Fatalf("a refreshed lane was refreshed again: %+v", sel)
	}
	stacked := f.facts(t, fakeState{}, workerlane.Assignment{Write: true, BaseResultID: "result-1"})
	if stacked.BaseCheckpoint != "cp-job-1" {
		t.Fatalf("stacked start = %+v", stacked)
	}
}

func TestM14StateReadsMergeAndClaimState(t *testing.T) {
	jobs := map[string]*api.WorkerTask{"applying": {MergeStatus: api.WorkerMergeStatusApplying}, "merged": {MergeStatus: api.WorkerMergeStatusMerged}, "unreadable": nil}
	snaps := map[string]claim.WorkspaceStateSnapshot{
		"recovering": {Readiness: claim.StateRecoveryRequired},
		"busy":       {Readiness: claim.StateReady, Command: claim.CommandRunning},
		"ready":      {Readiness: claim.StateReady, Command: claim.CommandIdle},
	}
	state := workerlane.M14State{
		Jobs: jobLookup(jobs),
		BranchState: func(root string) (claim.WorkspaceStateSnapshot, bool) {
			snap, ok := snaps[root]
			return snap, ok
		},
	}
	for job, want := range map[string]bool{"applying": true, "merged": false, "missing": false} {
		if got, err := state.PromotionUnsettled(t.Context(), job); err != nil || got != want {
			t.Fatalf("PromotionUnsettled(%s) = %v, %v", job, got, err)
		}
	}
	if _, err := state.PromotionUnsettled(t.Context(), "unreadable"); !errors.Is(err, errJobUnreadable) {
		t.Fatalf("PromotionUnsettled of an unreadable job = %v, want its read failure", err)
	}
	for root, want := range map[string][2]bool{"recovering": {true, false}, "busy": {false, true}, "ready": {false, false}, "unknown": {false, false}} {
		recovery, holders, _ := state.Readiness(t.Context(), root)
		if [2]bool{recovery, holders} != want {
			t.Fatalf("Readiness(%s) = %v %v", root, recovery, holders)
		}
	}
}

type jobLookup map[string]*api.WorkerTask

var errJobUnreadable = errors.New("job unreadable")

// A job without a task cannot be read.
func (j jobLookup) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := j[id]
	if ok && task == nil {
		return nil, false, errJobUnreadable
	}
	return task, ok, nil
}

// After a rejection the lane goes back to what its branch records it started
// from, also in a round whose assignment names no base, and never to one of
// the worker's own rejected results.
func TestARejectionReturnsTheLaneToItsRecordedStart(t *testing.T) {
	f := newRoundFixture(t)
	stacked := fakeState{origin: workspace.BranchOrigin{Chain: []string{"cp-base", "cp-below"}}}
	_, err := f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "reject-1"}, "result-1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject", err)
	if sel := workerlane.Select(f.facts(t, stacked, workerlane.Assignment{Write: true})); sel.Action != workerlane.ActionReset || sel.FromCheckpoint != "cp-base" {
		t.Fatalf("after the first rejection = %+v", sel)
	}

	f.round(t, "job-2", "result-2", "cp-job-2")
	_, err = f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "reject-2"}, "result-2", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject again", err)
	onRejected := fakeState{origin: workspace.BranchOrigin{Chain: []string{"cp-job-1", "cp-base"}}}
	if sel := workerlane.Select(f.facts(t, onRejected, workerlane.Assignment{Write: true})); sel.Action != workerlane.ActionReset || sel.FromCheckpoint != "cp-base" {
		t.Fatalf("a lane that started from a rejected result = %+v", sel)
	}
}

// A lane whose tree left with its view is prepared again from where it started,
// also when it had followed a landing or a rejection.
func TestALostLaneIsPreparedAgain(t *testing.T) {
	f := newRoundFixture(t)
	write := workerlane.Assignment{Write: true}
	lost := fakeState{origin: workspace.BranchOrigin{Lost: true, Chain: []string{"cp-start"}}}
	_, err := f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "reject-1"}, "result-1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject", err)
	reset, err := f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "reset"}, WorkerID: f.workerID, Facts: f.facts(t, fakeState{}, write)})
	testutil.FailErr(t, "reset", err)

	facts := f.facts(t, lost, write)
	if sel := workerlane.Select(facts); sel.Action != workerlane.ActionPrepare || sel.FromCheckpoint != "cp-start" {
		t.Fatalf("selection = %+v", sel)
	}
	again, err := f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "again"}, WorkerID: f.workerID, Facts: facts})
	testutil.FailErr(t, "prepare again", err)
	if again.Generation != reset.Generation+1 || again.Root == reset.Root {
		t.Fatalf("lost lane %+v was bound again: %+v", reset, again)
	}
	if after := f.facts(t, fakeState{}, write); workerlane.Select(after).Action != workerlane.ActionKeep {
		t.Fatalf("the new lane was not kept: %+v", after)
	}
}

// A round without changes leaves the lane as it was: a rejection of the
// earlier result still decides the next round's lane.
func TestRoundsWithoutChangesDoNotHideARejection(t *testing.T) {
	f := newRoundFixture(t)
	f.round(t, "job-2", "result-2", "")
	_, err := f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "reject-1"}, "result-1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject", err)
	got := f.facts(t, fakeState{}, workerlane.Assignment{Write: true})
	if got.LastChange != workerlane.ChangeRejected {
		t.Fatalf("after rejecting under a round without changes = %+v", got)
	}
	if sel := workerlane.Select(got); sel.Action == workerlane.ActionKeep {
		t.Fatalf("a rejected lane was kept: %+v", sel)
	}
}

// Refresh after a landing is conditional on the worker having no later round
// unsettled or holding an open change.
func TestLandedRefreshSkippedWhenLaterRoundOpenOrUnsettled(t *testing.T) {
	f := newRoundFixture(t)
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('landed-job-1', 'job-1', '/repo', '2026-11-12T00:00:00Z')`)
	testutil.FailErr(t, "landing receipt", err)
	_, err = f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "land-1"}, "result-1", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "landed-job-1"})
	testutil.FailErr(t, "land round 1", err)

	// Start round 2 unsettled: RefreshIdle must refuse while round 2 is unsettled.
	f.round(t, "job-2", "", "")
	got := f.facts(t, fakeState{}, workerlane.Assignment{Write: true})
	_, refreshed, err := f.lanes.RefreshIdle(t.Context(), workerlane.Request{
		Actor: f.actor, Op: workerrecords.Op{ID: "refresh-unsettled"}, WorkerID: f.workerID, Facts: got,
	})
	testutil.FailErr(t, "refresh while unsettled", err)
	if refreshed {
		t.Fatal("RefreshIdle refreshed while round 2 was unsettled")
	}

	// Settle round 2 with its own open checkpoint: kept, not refreshed.
	f.settleRound(t, "job-2", "result-2", "cp-job-2")
	got = f.facts(t, fakeState{}, workerlane.Assignment{Write: true})
	if sel := workerlane.Select(got); sel.Action != workerlane.ActionKeep {
		t.Fatalf("landed round 1 with open round 2 selected %+v, want keep", sel)
	}

	// Once round 2 also lands (no open change remains), refresh is selected.
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('landed-job-2', 'job-2', '/repo', '2026-11-12T00:01:00Z')`)
	testutil.FailErr(t, "landing receipt 2", err)
	_, err = f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "land-2"}, "result-2", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "landed-job-2"})
	testutil.FailErr(t, "land round 2", err)
	got = f.facts(t, fakeState{}, workerlane.Assignment{Write: true})
	if sel := workerlane.Select(got); sel.Action != workerlane.ActionRefresh {
		t.Fatalf("after both rounds landed selected %+v, want refresh", sel)
	}
}
