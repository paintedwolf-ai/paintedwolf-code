package workeroutcomes_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// chainRound is one round of a worker's chain. An empty leg with a running
// status leaves the round unsettled.
type chainRound struct {
	status  api.WorkerStatus
	leg     string
	next    int
	refused api.WorkerRoundNextRefused
	account bool
}

func (f *lifecycleFixture) runChain(t *testing.T, rounds []chainRound) []string {
	t.Helper()
	scope := api.TaskScope{Mode: api.TaskScopeModeRead}
	w := f.createWorker(t, "chain", "c-chain", "path-explorer", "read", "")
	jobs := make([]string, 0, len(rounds))
	for i, round := range rounds {
		job := f.enqueueAndAdmit(t, w, "job-chain-"+string(rune('1'+i)), api.WorkerStatusRunning, scope, "", nil)
		jobs = append(jobs, job)
		if round.status == api.WorkerStatusRunning {
			continue
		}
		result := f.settleJob(t, w, int64(i+1), job, round.status, round.leg, api.WorkerMergeStatus(""), "", true)
		var next any
		if round.next > 0 {
			next = round.next
		}
		_, err := f.db.ExecContext(t.Context(),
			`UPDATE worker_rounds SET next_round = ?, next_refused = ? WHERE job_id = ?`, next, string(round.refused), job)
		testutil.FailErr(t, "record what followed "+job, err)
		if round.account {
			_, err := f.records.AccountResult(t.Context(), f.actor, workerrecords.Op{ID: "account-" + job}, result)
			testutil.FailErr(t, "account "+job, err)
		}
	}
	return jobs
}

// A part whose worker carried on never holds the final report by itself, and
// whatever ends the chain always does until the coordinator accounts for it.
// The per-worker outcomes derived from the same records agree in every case.
func TestReportWaitsForWhatEndsAWorkersChain(t *testing.T) {
	const (
		complete = api.WorkerStatusComplete
		canceled = api.WorkerStatusCanceled
		failed   = api.WorkerStatusFailed
		running  = api.WorkerStatusRunning
	)
	part := chainRound{status: complete, leg: "partial", next: 2}
	cases := []struct {
		name       string
		rounds     []chainRound
		wantReason workeroutcomes.ReportEligibilityBlockReason
		holding    []int // 1-based rounds that hold the report
	}{
		{"worker still carrying on", []chainRound{part, {status: running}}, workeroutcomes.EligibilityBlockActiveWorkers, nil},
		{"next round refused", []chainRound{part, {status: complete, leg: "partial", refused: api.WorkerRoundNextRefusedResultsWaiting}}, workeroutcomes.EligibilityBlockUnaccountedResults, []int{2}},
		{"chain stopped", []chainRound{part, {status: canceled}}, workeroutcomes.EligibilityBlockUnaccountedResults, []int{2}},
		{"chain failed", []chainRound{part, {status: failed}}, workeroutcomes.EligibilityBlockUnaccountedResults, []int{2}},
		{"chain blocked", []chainRound{part, {status: complete, leg: "blocked"}}, workeroutcomes.EligibilityBlockUnaccountedResults, []int{2}},
		{"assignment finished", []chainRound{part, {status: complete, leg: "complete"}}, workeroutcomes.EligibilityBlockUnaccountedResults, []int{2}},
		{"finished before a new instruction", []chainRound{{status: complete, leg: "complete"}, {status: complete, leg: "complete", account: true}}, workeroutcomes.EligibilityBlockUnaccountedResults, []int{1}},
		{"finish accounted for", []chainRound{part, {status: complete, leg: "complete", account: true}}, workeroutcomes.EligibilityBlockNone, nil},
		{"stop accounted for", []chainRound{part, {status: canceled, account: true}}, workeroutcomes.EligibilityBlockNone, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			jobs := f.runChain(t, tc.rounds)
			var want []string
			for _, n := range tc.holding {
				want = append(want, jobs[n-1])
			}
			reading := f.read(t)
			got := reading.Obligations().UnaccountedJobIDs
			if !slices.Equal(got, want) {
				t.Errorf("results holding the report = %v, want %v", got, want)
			}
			decision := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
				Inputs: reading.EligibilityInputs(1, "run-1", "intent-1"), SurfaceMayFinish: true,
			})
			if decision.BlockReason != tc.wantReason || decision.Eligible != (tc.wantReason == workeroutcomes.EligibilityBlockNone) {
				t.Errorf("report decision = eligible %v, reason %q, want reason %q", decision.Eligible, decision.BlockReason, tc.wantReason)
			}

			facts, err := workeroutcomes.QuerySessionWorkerRounds(t.Context(), f.db, f.parentID)
			testutil.FailErr(t, "query worker rounds", err)
			outcomes := workeroutcomes.DeriveWorkerOutcomes(facts)
			if len(outcomes) != 1 || len(reading.Workers) != 1 {
				t.Fatalf("workers: %d derived, %d read, want one each", len(outcomes), len(reading.Workers))
			}
			outcome, worker := outcomes[0], reading.Workers[0]
			if working := worker.State == workerstate.Working; outcome.HasUnsettledRound != working {
				t.Errorf("derived round open = %v, reading state = %s", outcome.HasUnsettledRound, worker.State)
			}
			if outcome.JobID != worker.Key.JobID || outcome.Closed != worker.Closed {
				t.Errorf("derived latest %s closed %v, reading latest %s closed %v", outcome.JobID, outcome.Closed, worker.Key.JobID, worker.Closed)
			}
			if outcome.NeedsCoordinator && !slices.Contains(got, outcome.JobID) {
				t.Errorf("%s needs the coordinator but does not hold the report: %v", outcome.JobID, got)
			}
			if finished := worker.OutcomeStatus == "complete"; outcome.AssignmentComplete != finished {
				t.Errorf("derived assignment complete = %v, reading outcome = %q", outcome.AssignmentComplete, worker.OutcomeStatus)
			}
		})
	}
}
