package workerlane_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type fakeState struct {
	unsettled map[string]bool
	recovery  bool
	lost      bool
	// holds is the checkpoint the lane's next one would be built on.
	holds string
}

func (s fakeState) PromotionUnsettled(_ context.Context, jobID string) (bool, error) {
	return s.unsettled[jobID], nil
}

func (s fakeState) Readiness(context.Context, string) (bool, error) {
	return s.recovery, nil
}

func (s fakeState) Origin(context.Context, string) (workspace.BranchOrigin, error) {
	if s.lost {
		return workspace.BranchLost, nil
	}
	return workspace.BranchPresent, nil
}

func (s fakeState) Holds(context.Context, string, workspace.SettledCheckpoint) ([]string, error) {
	if s.holds == "" {
		return nil, nil
	}
	return []string{s.holds}, nil
}

// lineage has the worker's round on job-1 built on another worker's base.
func (f *roundFixture) lineage(own, base api.WorkerMergeStatus) *resultlineage.Lineage {
	parents := map[string][]string{"cp-job-1": {"cp-base"}, "cp-base": nil}
	return resultlineage.New([]resultlineage.Result{
		{JobID: "base", WorkerID: "other", CheckpointID: "cp-base", Status: base},
		{JobID: "job-1", WorkerID: f.workerID, CheckpointID: "cp-job-1", Status: own},
	}, func(id string) (resultlineage.Checkpoint, error) {
		return resultlineage.Checkpoint{Parents: parents[id]}, nil
	})
}

func (f *roundFixture) facts(t *testing.T, state fakeState, lineage *resultlineage.Lineage) workerlane.Facts {
	t.Helper()
	facts, err := f.lanes.FactsFor(t.Context(), state, lineage, fakeCheckpoints{}, f.actor, f.workerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts", err)
	return facts
}

// What the lane holds decides the next round's workspace: kept while it can be
// built on, new once the worker's own changes landed, and reset below anything
// rejected, whoever made it.
func TestTheLaneFollowsWhatItHolds(t *testing.T) {
	const pending, merged, rejected, orphaned = api.WorkerMergeStatusPending, api.WorkerMergeStatusMerged, api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned
	keep, refresh := workerlane.Selection{Action: workerlane.ActionKeep}, workerlane.Selection{Action: workerlane.ActionRefresh}
	reset := func(from string) workerlane.Selection {
		return workerlane.Selection{Action: workerlane.ActionReset, FromCheckpoint: from}
	}
	prepare := func(from string) workerlane.Selection {
		return workerlane.Selection{Action: workerlane.ActionPrepare, FromCheckpoint: from}
	}
	f := newRoundFixture(t)
	for _, tc := range []struct {
		name      string
		state     fakeState
		own, base api.WorkerMergeStatus
		want      workerlane.Selection
	}{
		{"nothing", fakeState{}, pending, pending, keep},
		{"its open result", fakeState{holds: "cp-job-1"}, pending, pending, keep},
		{"its landed result", fakeState{holds: "cp-job-1"}, merged, merged, refresh},
		{"its rejected result", fakeState{holds: "cp-job-1"}, rejected, pending, reset("cp-base")},
		{"its rejected result on a landed base", fakeState{holds: "cp-job-1"}, rejected, merged, reset("")},
		{"its result on a rejected base", fakeState{holds: "cp-job-1"}, orphaned, rejected, reset("")},
		{"an open result on a base rejected since", fakeState{holds: "cp-job-1"}, pending, rejected, reset("")},
		{"only its base", fakeState{holds: "cp-base"}, rejected, pending, keep},
		{"only a landed base", fakeState{holds: "cp-base"}, rejected, merged, keep},
		{"only a rejected base", fakeState{holds: "cp-base"}, orphaned, rejected, reset("")},
		{"a lost tree over its base", fakeState{holds: "cp-base", lost: true}, rejected, pending, prepare("cp-base")},
		{"a lost tree over a landed base", fakeState{holds: "cp-base", lost: true}, rejected, merged, prepare("")},
		{"a lost tree over a rejected base", fakeState{holds: "cp-base", lost: true}, orphaned, rejected, reset("")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := f.facts(t, tc.state, f.lineage(tc.own, tc.base))
			if got := workerlane.Select(facts); got != tc.want {
				t.Fatalf("lane holding %s = %+v, want %+v (facts %+v)", tc.name, got, tc.want, facts)
			}
		})
	}
}

func TestAnUnsettledLaneIsHeld(t *testing.T) {
	f := newRoundFixture(t)
	open := f.lineage(api.WorkerMergeStatusPending, api.WorkerMergeStatusPending)
	for want, state := range map[workerlane.HoldReason]fakeState{
		workerlane.HoldRecovery:  {recovery: true},
		workerlane.HoldPromotion: {unsettled: map[string]bool{"job-1": true}},
	} {
		if got := workerlane.Select(f.facts(t, state, open)); got.Hold != want {
			t.Errorf("hold = %+v, want %s", got, want)
		}
	}
}

func TestM14StateReadsMergeAndClaimState(t *testing.T) {
	jobs := map[string]*api.WorkerTask{"applying": {MergeStatus: api.WorkerMergeStatusApplying}, "merged": {MergeStatus: api.WorkerMergeStatusMerged}, "unreadable": nil}
	snaps := map[string]claim.WorkspaceStateSnapshot{
		"recovering": {Readiness: claim.StateRecoveryRequired},
		"ready":      {Readiness: claim.StateReady},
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
	for root, want := range map[string]bool{"recovering": true, "ready": false, "unknown": false} {
		if got, err := state.Readiness(t.Context(), root); err != nil || got != want {
			t.Fatalf("Readiness(%s) = %v, %v", root, got, err)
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

// A lane whose tree left with its view is prepared again under a new
// generation.
func TestALostLaneIsPreparedAgain(t *testing.T) {
	f := newRoundFixture(t)
	lineage := f.lineage(api.WorkerMergeStatusRejected, api.WorkerMergeStatusPending)
	before, _, err := f.records.LatestPreparation(t.Context(), f.actor, f.workerID)
	testutil.FailErr(t, "preparation", err)
	facts := f.facts(t, fakeState{lost: true, holds: "cp-base"}, lineage)
	again, err := f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "again"}, WorkerID: f.workerID, Facts: facts})
	testutil.FailErr(t, "prepare again", err)
	if again.Generation != before.BindingGeneration+1 || again.Root == before.PreparationRef {
		t.Fatalf("lost lane %+v was bound again: %+v", before, again)
	}
	replayed, err := f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "replayed"}, WorkerID: f.workerID, Facts: facts})
	testutil.FailErr(t, "replay", err)
	if replayed.Root != again.Root || replayed.Generation != again.Generation {
		t.Fatalf("a replay prepared another lane: %+v, want %+v", replayed, again)
	}
	lostAgain := f.facts(t, fakeState{lost: true, holds: "cp-base"}, lineage)
	next, err := f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "lost-again"}, WorkerID: f.workerID, Facts: lostAgain})
	testutil.FailErr(t, "replace lost generation for the same result", err)
	if next.Generation != again.Generation+1 || next.Root == again.Root {
		t.Fatalf("lost generation was replayed: %+v, want replacement for %+v", next, again)
	}
}

// An idle refresh leaves a lane alone that a running round uses.
func TestIdleRefreshLeavesARunningRoundsLane(t *testing.T) {
	f := newRoundFixture(t)
	landed := f.facts(t, fakeState{holds: "cp-job-1"}, f.lineage(api.WorkerMergeStatusMerged, api.WorkerMergeStatusMerged))
	refresh := func(op string) bool {
		t.Helper()
		_, refreshed, err := f.lanes.RefreshIdle(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: op}, WorkerID: f.workerID, Facts: landed})
		testutil.FailErr(t, op, err)
		return refreshed
	}
	f.round(t, "job-2", "", "")
	if refresh("while running") {
		t.Fatal("refreshed under a running round")
	}
	f.settleRound(t, "job-2", "result-2", "")
	if !refresh("while idle") {
		t.Fatal("an idle lane was not refreshed after its landing")
	}
}

// A rewind takes a landed change back from the project. A lane prepared before
// that still shows it, so the next round gets one prepared since, once.
func TestALaneFromBeforeAnUndoneLandingIsRefreshed(t *testing.T) {
	f := newRoundFixture(t)
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at, undone_at)
		VALUES ('landed-1', 'job-1', '/repo', ?1, ?1)`, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert the undone landing", err)
	_, err = f.records.SetChange(t.Context(), f.actor, workerrecords.Op{ID: "land"}, "result-1", workerrecords.Change{
		State: workerrecords.ChangeLanded, LandedChangeID: "landed-1",
	})
	testutil.FailErr(t, "land the result", err)

	merged := f.lineage(api.WorkerMergeStatusMerged, api.WorkerMergeStatusMerged)
	stale := f.facts(t, fakeState{}, merged)
	if got := workerlane.Select(stale); got.Action != workerlane.ActionRefresh {
		t.Fatalf("lane from before the rewind = %+v, want a refresh (facts %+v)", got, stale)
	}
	refreshed, err := f.lanes.Admit(t.Context(), workerlane.Request{Actor: f.actor, Op: workerrecords.Op{ID: "after-undo"}, WorkerID: f.workerID, Facts: stale})
	testutil.FailErr(t, "refresh the lane", err)
	if refreshed.Generation != stale.Generation+1 {
		t.Fatalf("refreshed lane = %+v, want generation %d", refreshed, stale.Generation+1)
	}
	if got := workerlane.Select(f.facts(t, fakeState{}, merged)); got.Action != workerlane.ActionKeep {
		t.Fatalf("lane prepared since the rewind = %+v, want it kept", got)
	}
}

func TestMigratedLandingHoldsTheLaneUntilItSettles(t *testing.T) {
	for _, newer := range []bool{false, true} {
		f := newAdmittedFixture(t)
		_, err := f.db.ExecContext(t.Context(), "INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result-1','job-1','complete','2026-11-12T00:00:00Z')")
		testutil.FailErr(t, "insert migrated result", err)
		_, err = f.db.ExecContext(t.Context(), "UPDATE worker_rounds SET settled_at=created_at, legacy_folder_holders=1 WHERE job_id='job-1'")
		testutil.FailErr(t, "migrate result without sealed checkpoint", err)
		if newer {
			f.round(t, "job-2", "result-2", "cp-job-2")
		}
		for _, status := range []api.WorkerMergeStatus{api.WorkerMergeStatusApplying, api.WorkerMergeStatusPending} {
			_, err := f.db.ExecContext(t.Context(), "UPDATE worker_jobs SET merge_status = ? WHERE id = 'job-1'", status)
			testutil.FailErr(t, "update landing", err)
			facts := f.facts(t, fakeState{unsettled: map[string]bool{"job-1": status == api.WorkerMergeStatusApplying}}, f.lineage(status, api.WorkerMergeStatusPending))
			choice := workerlane.Select(facts)
			if status == api.WorkerMergeStatusApplying && choice.Hold != workerlane.HoldPromotion ||
				status == api.WorkerMergeStatusPending && choice.Action != workerlane.ActionKeep {
				t.Fatalf("migrated %s, newer=%t: %+v from %+v", status, newer, choice, facts)
			}
		}
	}
}

func TestFailedLaneReadCannotBeUsedToKeepOrReplaceAFolder(t *testing.T) {
	f := newRoundFixture(t)
	state := workerlane.NewM14State(jobLookup{})
	lineage := f.lineage(api.WorkerMergeStatusPending, api.WorkerMergeStatusPending)
	ctx := t.Context()
	read := func() (workerlane.Facts, error) {
		return f.lanes.FactsFor(ctx, state, lineage, nil, f.actor, f.workerID, workerlane.Assignment{Write: true})
	}
	unread := errors.New("folder unavailable")
	state.BranchOrigin = func(string) (workspace.BranchOrigin, error) { return workspace.BranchLost, unread }
	if facts, err := read(); !errors.Is(err, unread) || facts.LaneLost {
		t.Fatalf("failed origin read: %+v, %v", facts, err)
	}
	state.BranchOrigin = func(string) (workspace.BranchOrigin, error) { return workspace.BranchUnknown, nil }
	if facts, err := read(); err == nil || facts.LaneLost {
		t.Fatalf("unknown origin: %+v, %v", facts, err)
	}

	f.ws.failRead = unread
	if facts, err := read(); !errors.Is(err, unread) || facts.LaneLost {
		t.Fatalf("failed volume check: %+v, %v", facts, err)
	}
	for _, facts := range []workerlane.Facts{
		{Write: true, HasLane: true},
		{Write: true, HasLane: true, LaneLanded: true, Generation: 1},
		{Write: true},
	} {
		binding, err := f.lanes.Admit(ctx, workerlane.Request{Actor: f.actor, WorkerID: f.workerID, Facts: facts})
		if !errors.Is(err, unread) || binding.Root != "" || len(f.ws.created) != 1 {
			t.Fatalf("admission %+v after failed read: %+v, %v, created %v", facts, binding, err, f.ws.created)
		}
	}
}
