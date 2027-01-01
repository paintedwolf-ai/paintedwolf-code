package workeroutcomes_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type finishedJob struct {
	ID     string            `json:"id"`
	Status api.WorkerStatus  `json:"status"`
	Result *api.WorkerResult `json:"-"`
}

func (j finishedJob) String() string {
	return fmt.Sprintf("%s job, result %+v, leg %q", j.Status, *j.Result, j.Result.CompletionReport.LegStatus)
}

// everyFinishedJob crosses each typed fact a standing is read from.
func everyFinishedJob() []finishedJob {
	provenances := []api.WorkerResultProvenance{
		"", api.WorkerResultProvenanceCompleteLeg, api.WorkerResultProvenanceCancelCompleteLeg, api.WorkerResultProvenanceDecisionPending,
		api.WorkerResultProvenanceStopped, api.WorkerResultProvenanceReportMissing, api.WorkerResultProvenanceSpendLimit,
	}
	type next struct {
		round   int
		refused api.WorkerRoundNextRefused
	}
	nexts := []next{{}, {round: 2}}
	for _, refused := range api.AllWorkerRoundNextRefusedValues() {
		nexts = append(nexts, next{refused: refused})
	}
	var jobs []finishedJob
	for _, status := range []api.WorkerStatus{api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled} {
		for _, summary := range append(api.AllWorkerSummaryStatusValues(), "") {
			for _, leg := range []api.CompletionLegStatus{"", api.CompletionLegStatusComplete, api.CompletionLegStatusPartial, api.CompletionLegStatusBlocked} {
				for _, provenance := range provenances {
					for _, n := range nexts {
						jobs = append(jobs, finishedJob{ID: fmt.Sprintf("job-%d", len(jobs)), Status: status, Result: &api.WorkerResult{
							Status: string(summary), Provenance: provenance, NextRound: n.round, NextRefused: n.refused,
							CompletionReport: &api.WorkerCompletionReport{LegStatus: leg},
						}})
					}
				}
			}
		}
	}
	return jobs
}

// What the host recorded decides each standing. The cases cover every finished job once.
func TestEveryFinishedResultHasOneStanding(t *testing.T) {
	seen := map[workerstate.ResultStanding]bool{}
	for _, job := range everyFinishedJob() {
		summary, leg := api.WorkerSummaryStatus(job.Result.Status), job.Result.CompletionReport.LegStatus
		stopped := job.Status == api.WorkerStatusCanceled || (job.Status == api.WorkerStatusComplete && summary == api.WorkerSummaryStatusCanceled)
		asks := job.Status != api.WorkerStatusCanceled && (summary == api.WorkerSummaryStatusNeedsDecision || summary == api.WorkerSummaryStatusHeld)
		endedByHost := slices.Contains([]api.WorkerResultProvenance{
			api.WorkerResultProvenanceDecisionPending, api.WorkerResultProvenanceReportMissing, api.WorkerResultProvenanceSpendLimit,
		}, job.Result.Provenance)
		reportsComplete := leg == "complete" || (leg == "" && summary != "")
		deliversWork := summary == api.WorkerSummaryStatusComplete || summary == api.WorkerSummaryStatusOpen || (summary == "" && leg == "complete")

		want := workerstate.StandingNeedsCoordinator
		switch {
		case asks:
		case job.Result.NextRound > 0:
			want = workerstate.StandingContinues
		case job.Result.NextRefused != "":
		case stopped:
			want = workerstate.StandingStopped
		case job.Status == api.WorkerStatusComplete && !endedByHost && reportsComplete && deliversWork:
			want = workerstate.StandingComplete
		}
		got := workeroutcomes.TaskResultStanding(&api.WorkerTask{ID: job.ID, Status: job.Status, Result: job.Result})
		if got != want {
			t.Fatalf("%s has standing %q, want %q", job, got, want)
		}
		seen[got] = true
	}
	for _, standing := range []workerstate.ResultStanding{
		workerstate.StandingContinues, workerstate.StandingNeedsCoordinator, workerstate.StandingComplete, workerstate.StandingStopped,
	} {
		if !seen[standing] {
			t.Fatalf("no finished job has standing %q", standing)
		}
	}
}

// The round, the projected outcome and the stored records give the same standing as the job,
// whether the next round is recorded on the round or only in the result.
func TestResultStandingReadersAgree(t *testing.T) {
	jobs := everyFinishedJob()
	database := testdbfixture.Open(t, "result-standings.db")
	seedStandingWorker(t, database)
	inRounds, inResults := make([]finishedJob, len(jobs)), make([]finishedJob, len(jobs))
	want := make(map[string]workerstate.ResultStanding, 2*len(jobs))
	for i, job := range jobs {
		standing := workeroutcomes.TaskResultStanding(&api.WorkerTask{ID: job.ID, Status: job.Status, Result: job.Result})
		round := workerrecords.Round{SettledAt: "2026-12-21T12:01:00Z", NextRound: int64(job.Result.NextRound), NextRefused: job.Result.NextRefused}
		bare := *job.Result
		bare.NextRound, bare.NextRefused = 0, ""
		if got := workeroutcomes.NeedOf(false, round, &api.WorkerTask{Status: job.Status, Result: &bare}, workerrecords.Disposition{}).Standing; got != standing {
			t.Fatalf("%s: round standing %q, job standing %q", job, got, standing)
		}
		if job.Status == api.WorkerStatusComplete && job.Result.Status != "" {
			projected := workeroutcomes.SummaryInput{
				Report: workercompletion.ReportFromWire(job.Result.CompletionReport), Provenance: job.Result.Provenance,
				NextRound: job.Result.NextRound, NextRefused: job.Result.NextRefused,
			}
			if got := projected.Standing(job.Result.Status); got != standing {
				t.Fatalf("%s: projected standing %q, job standing %q", job, got, standing)
			}
		}
		inRounds[i], inResults[i] = job, job
		inRounds[i].ID, inResults[i].ID = "round-"+job.ID, "result-"+job.ID
		want[inRounds[i].ID], want[inResults[i].ID] = standing, standing
	}
	insertFinishedJobs(t, database, inRounds, true)
	insertFinishedJobs(t, database, inResults, false)

	ids := make([]string, 0, len(want))
	for id := range want {
		ids = append(ids, id)
	}
	got := readStandings(t, database, ids...)
	if len(got) != len(want) {
		t.Fatalf("%d standings for %d finished jobs", len(got), len(want))
	}
	for id, standing := range want {
		if got[id].Err != nil || got[id].Standing != standing {
			t.Fatalf("%s: stored standing %+v, want %q", id, got[id], standing)
		}
	}
}

// A running job has no standing yet; a job that cannot be answered fails the read.
func TestResultStandingsNeverGuess(t *testing.T) {
	database := testdbfixture.Open(t, "result-standings.db")
	seedStandingWorker(t, database)
	insert := func(id string, status api.WorkerStatus, result string) {
		_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, hold_reason, result_json, prompt, brief, created_at)
			VALUES (?1, ?2, 'coord', 'implementer', ?3, iif(?3 = 'held', 'pause', ''), ?4, 'work', 'work', '2026-05-01T10:00:00Z')`, id, testdbseed.DefaultProjectID, status, result)
		testutil.FailErr(t, "insert "+id, err)
	}
	var unfinished []string
	for _, status := range api.AllWorkerStatusValues() {
		switch status {
		case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
			insert(string(status), status, "")
			unfinished = append(unfinished, string(status))
		}
	}
	insert("finished", api.WorkerStatusComplete, `{"status":"complete"}`)
	got := readStandings(t, database, append(unfinished, "finished")...)
	if got["finished"] != (workeroutcomes.JobStanding{Kind: workeroutcomes.StandingKnown, Standing: workerstate.StandingComplete}) {
		t.Fatalf("finished job reads %+v", got["finished"])
	}
	for _, id := range unfinished {
		if got[id].Kind != workeroutcomes.StandingRunning {
			t.Fatalf("unfinished job %s reads %+v", id, got[id])
		}
	}

	insert("unreadable", api.WorkerStatusComplete, `[]`)
	insert("unsettled", api.WorkerStatusComplete, `{"status":"complete"}`)
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at)
		VALUES ('worker', 1, 'unsettled', 'local', 'op', '2026-05-01T10:00:00Z')`)
	testutil.FailErr(t, "insert unsettled round", err)
	got = readStandings(t, database, "finished", "unreadable", "unsettled", "missing")
	if got["finished"].Kind != workeroutcomes.StandingKnown || got["missing"].Kind != workeroutcomes.StandingGone {
		t.Fatalf("other jobs hide these: %+v", got)
	}
	for _, id := range []string{"unreadable", "unsettled"} {
		if got[id].Kind != workeroutcomes.StandingUnreadable || !errors.Is(got[id].Err, workeroutcomes.ErrResultStandingUnknown) {
			t.Fatalf("%s reads %+v", id, got[id])
		}
	}
}

func TestParentReadingRefusesMalformedSettledResult(t *testing.T) {
	f := newLifecycleFixture(t)
	w := f.createWorker(t, "broken", "c-broken", "path-explorer", "read", "")
	id := f.enqueueAndAdmit(t, w, "broken-job", api.WorkerStatusRunning, api.TaskScope{Mode: api.TaskScopeModeRead}, "", nil)
	f.settleJob(t, w, 1, id, api.WorkerStatusComplete, "complete", "", "", true)
	if before := f.read(t); !before.Known {
		t.Fatalf("intact reading unknown: %+v", before)
	}
	_, err := f.db.ExecContext(t.Context(), "UPDATE worker_jobs SET result_json = '[]' WHERE id = ?", id)
	testutil.FailErr(t, "damage settled result", err)
	reading, err := workeroutcomes.ReadParent(t.Context(), workeroutcomes.ReadParentRequest{
		ProjectID: f.projectID, CoordinatorSessionID: f.parentID, WorkerEnabled: true,
		Ledger: f.tasks, Facts: workeroutcomes.WorkerFactsPort{Records: f.records, Decisions: f.decisions},
	})
	if err == nil || reading.Known {
		t.Fatalf("damaged result yielded %+v, error %v", reading, err)
	}
}

func readStandings(t *testing.T, database *db.Store, ids ...string) map[string]workeroutcomes.JobStanding {
	t.Helper()
	tx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	standings, err := workeroutcomes.ReadResultStandings(t.Context(), tx, ids)
	testutil.FailErr(t, "read standings", err)
	return standings
}

func seedStandingWorker(t *testing.T, database *db.Store) {
	t.Helper()
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `INSERT INTO workers (id, project_id, session_id, name, agent_type, scope_mode, operation_id, created_at, updated_at)
		VALUES ('worker', ?, 'coord', 'implementer-1', 'implementer', 'write', 'op', '2026-05-01T10:00:00Z', '2026-05-01T10:00:00Z')`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert worker", err)
}

// insertFinishedJobs stores jobs as settled rounds of one worker, with the next round on the
// round alone, or as jobs without a round.
func insertFinishedJobs(t *testing.T, database *db.Store, jobs []finishedJob, asRounds bool) {
	t.Helper()
	type row struct {
		finishedJob
		ResultJSON  string                     `json:"result"`
		NextRound   int                        `json:"next_round"`
		NextRefused api.WorkerRoundNextRefused `json:"next_refused"`
	}
	rows := make([]row, len(jobs))
	for i, job := range jobs {
		result := *job.Result
		rows[i] = row{finishedJob: job, NextRound: result.NextRound, NextRefused: result.NextRefused}
		if asRounds {
			result.NextRound, result.NextRefused = 0, ""
		}
		raw, err := json.Marshal(result)
		testutil.FailErr(t, "encode result", err)
		rows[i].ResultJSON = string(raw)
	}
	encoded, err := json.Marshal(rows)
	testutil.FailErr(t, "encode jobs", err)
	exec := func(query string, args ...any) {
		_, err := database.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, "insert finished jobs", err)
	}
	exec(`INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, result_json, prompt, brief, created_at)
		SELECT value->>'id', ?, 'coord', 'implementer', value->>'status', value->>'result', 'work', 'work', '2026-05-01T10:00:00Z' FROM json_each(?)`,
		testdbseed.DefaultProjectID, string(encoded))
	if asRounds {
		exec(`INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id, next_round, next_refused)
			SELECT 'worker', key + 1, value->>'id', 'local', 'op', '2026-05-01T10:00:00Z', '2026-05-01T10:01:00Z', '', NULLIF(value->>'next_round', 0), value->>'next_refused' FROM json_each(?)`,
			string(encoded))
	}
}
