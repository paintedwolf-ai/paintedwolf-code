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

// chainRound is one round of a worker's chain. A round whose status is not
// terminal stays open.
type chainRound struct {
	status  api.WorkerStatus
	leg     string
	next    int
	refused api.WorkerRoundNextRefused
}

type chain struct {
	rounds  []chainRound
	asking  bool
	closed  bool
	account bool // account for the last settled result
}

func (f *lifecycleFixture) runChain(t *testing.T, c chain) (workerrecords.Worker, []string) {
	t.Helper()
	scope := api.TaskScope{Mode: api.TaskScopeModeRead}
	w := f.createWorker(t, "chain", "c-chain", "path-explorer", "read", "")
	jobs := make([]string, 0, len(c.rounds))
	lastResult := ""
	for i, round := range c.rounds {
		job := "job-chain-" + string(rune('1'+i))
		status := api.WorkerStatusRunning
		if !round.status.IsTerminal() {
			status = round.status
		}
		jobs = append(jobs, f.enqueueAndAdmit(t, w, job, status, scope, "", nil))
		if !round.status.IsTerminal() {
			continue
		}
		var next any
		if round.next > 0 {
			next = round.next
		}
		_, err := f.db.ExecContext(t.Context(),
			`UPDATE worker_rounds SET next_round = ?, next_refused = ? WHERE job_id = ?`, next, string(round.refused), job)
		testutil.FailErr(t, "record what followed "+job, err)
		lastResult = f.settleJob(t, w, int64(i+1), job, round.status, round.leg, api.WorkerMergeStatus(""), "", true)
	}
	if c.asking {
		f.decisions.byChild["c-chain"] = api.WorkerDecisionRequest{WorkerID: jobs[len(jobs)-1], Question: "Proceed?"}
	}
	if c.account {
		_, err := f.records.AccountResult(t.Context(), f.actor, workerrecords.Op{ID: "account-last"}, lastResult)
		testutil.FailErr(t, "account last result", err)
	}
	if c.closed {
		_, err := f.records.Close(t.Context(), f.actor, workerrecords.Op{ID: "close"}, w.ID, "done")
		testutil.FailErr(t, "close worker", err)
	}
	return w, jobs
}

// assertDerivationAgrees checks the per-worker outcome derived from the worker
// records against the coordinator's reading of the same store.
func (f *lifecycleFixture) assertDerivationAgrees(t *testing.T, workerID string, reading workeroutcomes.ParentReading) {
	t.Helper()
	facts, err := workeroutcomes.QuerySessionWorkerRounds(t.Context(), f.db, f.parentID)
	testutil.FailErr(t, "query worker rounds", err)
	outcomes := workeroutcomes.DeriveWorkerOutcomes(facts)
	outcome := outcomes[slices.IndexFunc(outcomes, func(o workeroutcomes.WorkerCoordinatorNeed) bool { return o.WorkerRecordID == workerID })]
	worker := reading.Workers[slices.IndexFunc(reading.Workers, func(w workeroutcomes.WorkerReading) bool { return w.Key.WorkerID == workerID })]

	open := slices.Contains([]workerstate.State{workerstate.Working, workerstate.Asking, workerstate.Waiting}, worker.State)
	if outcome.HasUnsettledRound != open {
		t.Errorf("derived round open = %v, reading state = %s", outcome.HasUnsettledRound, worker.State)
	}
	if outcome.JobID != worker.Key.JobID || outcome.Closed != worker.Closed {
		t.Errorf("derived latest %s closed %v, reading latest %s closed %v", outcome.JobID, outcome.Closed, worker.Key.JobID, worker.Closed)
	}
	if outcome.NeedsCoordinator && !slices.Contains(worker.UnaccountedJobs, outcome.JobID) {
		t.Errorf("%s needs the coordinator but does not hold the report: %v", outcome.JobID, worker.UnaccountedJobs)
	}
	if finished := !open && worker.OutcomeStatus == "complete"; (outcome.Standing == workeroutcomes.StandingComplete) != finished {
		t.Errorf("derived standing = %q, reading %s with outcome %q", outcome.Standing, worker.State, worker.OutcomeStatus)
	}
}

func (f *lifecycleFixture) assertReport(t *testing.T, reading workeroutcomes.ParentReading, wantReason workeroutcomes.ReportEligibilityBlockReason, wantHolding []string) {
	t.Helper()
	if got := reading.Obligations().UnaccountedJobIDs; !slices.Equal(got, wantHolding) {
		t.Errorf("results holding the report = %v, want %v", got, wantHolding)
	}
	decision := workeroutcomes.EvaluateReportEligibility(workeroutcomes.ReportEligibilityRequest{
		Inputs: reading.EligibilityInputs(1, "run-1", "intent-1"), SurfaceMayFinish: true,
	})
	if decision.BlockReason != wantReason || decision.Eligible != (wantReason == workeroutcomes.EligibilityBlockNone) {
		t.Errorf("report decision = eligible %v, reason %q, want reason %q", decision.Eligible, decision.BlockReason, wantReason)
	}
}

// However a chain ends, its last result holds the final report until the
// coordinator accounts for it, whether or not the worker is closed. The part
// before it never does.
func TestFinalReportWaitsForTheResultThatEndsAChain(t *testing.T) {
	part := chainRound{status: api.WorkerStatusComplete, leg: "partial", next: 2}
	endings := map[string]chainRound{
		"complete": {status: api.WorkerStatusComplete, leg: "complete"},
		"blocked":  {status: api.WorkerStatusComplete, leg: "blocked"},
		"partial":  {status: api.WorkerStatusComplete, leg: "partial"},
		"refused":  {status: api.WorkerStatusComplete, leg: "partial", refused: api.WorkerRoundNextRefusedResultsWaiting},
		"failed":   {status: api.WorkerStatusFailed},
		"stopped":  {status: api.WorkerStatusCanceled},
	}
	for name, ending := range endings {
		for _, account := range []bool{false, true} {
			for _, closed := range []bool{false, true} {
				t.Run(name+map[bool]string{true: " accounted"}[account]+map[bool]string{true: " closed"}[closed], func(t *testing.T) {
					f := newLifecycleFixture(t)
					w, jobs := f.runChain(t, chain{rounds: []chainRound{part, ending}, account: account, closed: closed})
					reading := f.read(t)
					if account {
						f.assertReport(t, reading, workeroutcomes.EligibilityBlockNone, nil)
					} else {
						f.assertReport(t, reading, workeroutcomes.EligibilityBlockUnaccountedResults, jobs[1:])
					}
					f.assertDerivationAgrees(t, w.ID, reading)
				})
			}
		}
	}
}

// While a worker carries on, the open round holds the report, not the parts
// already delivered.
func TestFinalReportWaitsForAWorkerCarryingOn(t *testing.T) {
	part := chainRound{status: api.WorkerStatusComplete, leg: "partial", next: 2}
	for name, tc := range map[string]struct {
		chain  chain
		reason workeroutcomes.ReportEligibilityBlockReason
	}{
		"running": {chain{rounds: []chainRound{part, {status: api.WorkerStatusRunning}}}, workeroutcomes.EligibilityBlockActiveWorkers},
		"queued":  {chain{rounds: []chainRound{part, {status: api.WorkerStatusPending}}}, workeroutcomes.EligibilityBlockActiveWorkers},
		"parked":  {chain{rounds: []chainRound{part, {status: api.WorkerStatusWaiting}}}, workeroutcomes.EligibilityBlockActiveWorkers},
		"asking":  {chain{rounds: []chainRound{part, {status: api.WorkerStatusHeld}}, asking: true}, workeroutcomes.EligibilityBlockAskingDecisions},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLifecycleFixture(t)
			w, _ := f.runChain(t, tc.chain)
			reading := f.read(t)
			f.assertReport(t, reading, tc.reason, nil)
			f.assertDerivationAgrees(t, w.ID, reading)
		})
	}
}

// A result settled before a later instruction started more work was never
// answered by that work, so it still holds the report.
func TestEarlierFinishedResultStillHoldsTheReport(t *testing.T) {
	f := newLifecycleFixture(t)
	finished := chainRound{status: api.WorkerStatusComplete, leg: "complete"}
	w, jobs := f.runChain(t, chain{rounds: []chainRound{finished, finished}, account: true})
	reading := f.read(t)
	f.assertReport(t, reading, workeroutcomes.EligibilityBlockUnaccountedResults, jobs[:1])
	f.assertDerivationAgrees(t, w.ID, reading)
}

// A worker held for another worker's output agrees in both readings while that
// worker runs and after it fails.
func TestWaitingWorkerAgreesInBothReadings(t *testing.T) {
	f := newLifecycleFixture(t)
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	producer := f.createWorker(t, "producer", "c-prod", "implementer", "write", "")
	job := f.enqueueAndAdmit(t, producer, "job-prod", api.WorkerStatusRunning, scope, "wt/prod", nil)
	dependent := f.createWorker(t, "dependent", "", "implementer", "write", "")
	f.enqueueAndAdmit(t, dependent, "job-dep", api.WorkerStatusPending, scope, "wt/dep", []string{job})

	reading := f.read(t)
	f.assertReport(t, reading, workeroutcomes.EligibilityBlockActiveWorkers, nil)
	f.assertDerivationAgrees(t, dependent.ID, reading)

	f.settleJob(t, producer, 1, job, api.WorkerStatusFailed, "", api.WorkerMergeStatus(""), "", true)
	reading = f.read(t)
	f.assertReport(t, reading, workeroutcomes.EligibilityBlockActionablePrerequisites, []string{job})
	f.assertDerivationAgrees(t, dependent.ID, reading)
	f.assertDerivationAgrees(t, producer.ID, reading)
}
