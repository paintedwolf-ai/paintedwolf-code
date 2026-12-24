package workerlane_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type fakeState struct {
	unsettled map[string]bool
	recovery  bool
	holders   bool
}

func (s fakeState) PromotionUnsettled(_ context.Context, jobID string) (bool, error) {
	return s.unsettled[jobID], nil
}

func (s fakeState) Readiness(context.Context, string) (bool, bool, error) {
	return s.recovery, s.holders, nil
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

// A lost lane is replaced once from what it held, and a later landing or rejection of its result
// still switches the new one.
func TestALostLaneIsReplacedFromWhatItHeld(t *testing.T) {
	write := workerlane.Assignment{Write: true}
	for state, from := range map[string]string{"": "cp-job-1", workerrecords.ChangeShelved: "cp-job-1", workerrecords.ChangeRejected: ""} {
		t.Run("change="+state, func(t *testing.T) {
			f := newRoundFixture(t)
			prepare := func(job string) workerlane.Binding {
				t.Helper()
				binding, err := f.lanes.Admit(t.Context(), workerlane.Request{
					Actor: f.actor, Op: workerrecords.Op{ID: "lane:" + job}, WorkerID: f.workerID, Facts: f.facts(t, fakeState{}, write),
				})
				testutil.FailErr(t, "prepare the lane of "+job, err)
				return binding
			}
			set := func(state string) {
				t.Helper()
				change := workerrecords.Change{State: state}
				if state == workerrecords.ChangeShelved {
					change.ShelveReason = "later"
				}
				_, err := f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "set-" + state}, "result-1", change)
				testutil.FailErr(t, "decide on the result", err)
			}
			if state != "" {
				set(state)
			}
			held := prepare("job-2")
			f.ws.lost = map[string]bool{held.Root: true}
			created := len(f.ws.created)

			// The round that prepared the lost lane prepares its replacement as the same operation.
			replaced := prepare("job-2")
			if replaced.Root == held.Root || len(f.ws.created) != created+1 || f.ws.created[created].parent != from {
				t.Fatalf("lane after the loss = %+v, created %+v", replaced, f.ws.created)
			}
			if again := prepare("job-3"); again.Root != replaced.Root {
				t.Fatalf("the lane moved again: %+v", again)
			}
			if state == workerrecords.ChangeRejected {
				return
			}
			set(workerrecords.ChangeRejected)
			if reset := prepare("job-4"); reset.Root == replaced.Root || reset.Action != workerlane.ActionReset {
				t.Fatalf("a rejected result stayed in the new lane: %+v", reset)
			}
		})
	}
}
