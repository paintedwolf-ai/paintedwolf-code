package workeroutcomes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultStanding is what a finished worker result asks of its coordinator.
type ResultStanding string

const (
	// StandingContinues is a part whose worker carries on into a further round.
	StandingContinues ResultStanding = "continues"
	// StandingNeedsCoordinator is a result whose worker cannot go on without its coordinator.
	StandingNeedsCoordinator ResultStanding = "needs_coordinator"
	// StandingComplete is a result that finished the assignment.
	StandingComplete ResultStanding = "complete"
	// StandingStopped is a round that was stopped before it finished.
	StandingStopped ResultStanding = "stopped"
)

// CarriesOn reports whether the worker works on by itself, so nothing waits on this result.
func (s ResultStanding) CarriesOn() bool { return s == StandingContinues }

// StartsCoordinatorTurn reports whether the result starts a coordinator turn. A stop starts none:
// whoever stopped the worker decided it.
func (s ResultStanding) StartsCoordinatorTurn() bool {
	return s == StandingNeedsCoordinator || s == StandingComplete
}

// ErrResultStandingUnknown reports a job whose records do not establish its result's standing.
var ErrResultStandingUnknown = errors.New("worker result standing unknown")

// resultFacts are the recorded facts a standing is derived from.
type resultFacts struct {
	jobStatus   api.WorkerStatus
	status      api.WorkerSummaryStatus
	legStatus   string
	provenance  api.WorkerResultProvenance
	nextRound   int
	nextRefused api.WorkerRoundNextRefused
}

// factsFromResult reads the facts a stored result carries.
func factsFromResult(jobStatus api.WorkerStatus, result *api.WorkerResult) resultFacts {
	facts := resultFacts{jobStatus: jobStatus}
	if result == nil {
		return facts
	}
	facts.status = api.WorkerSummaryStatus(strings.TrimSpace(result.Status))
	facts.provenance = result.Provenance
	facts.nextRound = result.NextRound
	facts.nextRefused = result.NextRefused
	if result.CompletionReport != nil {
		facts.legStatus = string(result.CompletionReport.LegStatus)
	}
	return facts.normalized()
}

// withRound applies what the round recorded at settlement over the copy in its result.
func (f resultFacts) withRound(nextRound int, nextRefused api.WorkerRoundNextRefused) resultFacts {
	if nextRound > 0 {
		f.nextRound = nextRound
	}
	if nextRefused != "" {
		f.nextRefused = nextRefused
	}
	return f.normalized()
}

func (f resultFacts) normalized() resultFacts {
	f.legStatus = strings.ToLower(strings.TrimSpace(f.legStatus))
	f.nextRefused = api.WorkerRoundNextRefused(strings.TrimSpace(string(f.nextRefused)))
	if f.status == "" && f.legStatus != "" {
		f.status = api.WorkerSummaryStatus(workercloseout.StateFromLegStatus(f.legStatus))
	}
	return f
}

func (f resultFacts) hostEnded() bool {
	switch f.provenance {
	case "", api.WorkerResultProvenanceCompleteLeg, api.WorkerResultProvenanceCancelCompleteLeg, api.WorkerResultProvenanceStopped:
		return false
	case api.WorkerResultProvenanceDecisionPending, api.WorkerResultProvenanceReportMissing, api.WorkerResultProvenanceSpendLimit:
	}
	return true
}

// standing is the one derivation every reader of a finished result uses. Whatever does not
// prove that the worker carries on, was stopped or finished goes to the coordinator.
func (f resultFacts) standing() ResultStanding {
	awaitsDecision := f.status == api.WorkerSummaryStatusNeedsDecision || f.status == api.WorkerSummaryStatusHeld
	switch {
	case awaitsDecision && f.jobStatus != api.WorkerStatusCanceled:
		return StandingNeedsCoordinator
	case api.WorkerCarriesOn(f.nextRound, f.nextRefused):
		return StandingContinues
	case f.jobStatus == api.WorkerStatusCanceled || (f.jobStatus != api.WorkerStatusFailed && f.status == api.WorkerSummaryStatusCanceled):
		return StandingStopped
	case f.finishedAssignment():
		return StandingComplete
	}
	return StandingNeedsCoordinator
}

func (f resultFacts) finishedAssignment() bool {
	if f.hostEnded() || (f.jobStatus != "" && f.jobStatus != api.WorkerStatusComplete) {
		return false
	}
	switch f.status {
	case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusOpen:
		return f.legStatus == "" || f.legStatus == string(api.WorkerSummaryStatusComplete)
	case api.WorkerSummaryStatusFailed, api.WorkerSummaryStatusCanceled, api.WorkerSummaryStatusNeedsDecision,
		api.WorkerSummaryStatusHeld, api.WorkerSummaryStatusPartial:
		return false
	}
	return false
}

// TaskResultStanding derives the standing of a settled worker job.
func TaskResultStanding(task *api.WorkerTask) ResultStanding {
	if task == nil {
		return StandingNeedsCoordinator
	}
	return factsFromResult(task.Status, task.Result).standing()
}

// Standing derives the standing of a projected worker outcome.
func (in SummaryInput) Standing(projectedStatus string) ResultStanding {
	status := strings.TrimSpace(projectedStatus)
	if status == "" {
		status = strings.TrimSpace(in.Status)
	}
	return resultFacts{
		status:      api.WorkerSummaryStatus(status),
		legStatus:   in.Report.LegStatus,
		provenance:  in.Provenance,
		nextRound:   in.NextRound,
		nextRefused: in.NextRefused,
	}.normalized().standing()
}

// StandingKind classifies what reading one job's standing produced.
type StandingKind string

const (
	StandingKnown      StandingKind = "known"
	StandingRunning    StandingKind = "running"
	StandingGone       StandingKind = "gone"
	StandingUnreadable StandingKind = "unreadable"
)

// JobStanding is the per-job outcome of reading worker result standings.
type JobStanding struct {
	Kind     StandingKind
	Standing ResultStanding
	Err      error
}

// ReadResultStandings reads, in tx, the per-job standing state of every job in
// jobIDs, earlier rounds included. Missing jobs are StandingGone and malformed
// or unsettled ones are StandingUnreadable without hiding other jobs. Only a
// failure of the whole read returns an error.
func ReadResultStandings(ctx context.Context, tx *sql.Tx, jobIDs []string) (map[string]JobStanding, error) {
	out := make(map[string]JobStanding, len(jobIDs))
	if len(jobIDs) == 0 {
		return out, nil
	}
	encoded, err := json.Marshal(jobIDs)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT wanted.value, j.id IS NOT NULL, COALESCE(j.status, ''), COALESCE(j.result_json, ''),
		       r.job_id IS NOT NULL, r.settled_at IS NOT NULL,
		       COALESCE(r.next_round, 0), COALESCE(r.next_refused, '')
		  FROM json_each(?) AS wanted
		  LEFT JOIN worker_jobs j ON j.id = wanted.value
		  LEFT JOIN worker_rounds r ON r.job_id = j.id`, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("read worker result standings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row standingRow
		if err := rows.Scan(&row.jobID, &row.exists, &row.status, &row.resultJSON, &row.hasRound, &row.settled, &row.nextRound, &row.nextRefused); err != nil {
			return nil, fmt.Errorf("scan worker result standing: %w", err)
		}
		out[row.jobID] = row.outcome()
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read worker result standings: %w", err)
	}
	return out, nil
}

type standingRow struct {
	jobID       string
	exists      bool
	status      api.WorkerStatus
	resultJSON  string
	hasRound    bool
	settled     bool
	nextRound   int
	nextRefused api.WorkerRoundNextRefused
}

func (r standingRow) outcome() JobStanding {
	if !r.exists {
		return JobStanding{Kind: StandingGone}
	}
	switch r.status {
	case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
		return JobStanding{Kind: StandingRunning}
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
	default:
		return JobStanding{
			Kind: StandingUnreadable,
			Err:  fmt.Errorf("%w: job %s has status %q", ErrResultStandingUnknown, r.jobID, r.status),
		}
	}
	if r.hasRound && !r.settled {
		return JobStanding{
			Kind: StandingUnreadable,
			Err:  fmt.Errorf("%w: job %s finished but its round is not settled", ErrResultStandingUnknown, r.jobID),
		}
	}
	var result *api.WorkerResult
	if strings.TrimSpace(r.resultJSON) != "" {
		result = &api.WorkerResult{}
		if err := json.Unmarshal([]byte(r.resultJSON), result); err != nil {
			return JobStanding{
				Kind: StandingUnreadable,
				Err:  fmt.Errorf("%w: job %s: %w", ErrResultStandingUnknown, r.jobID, err),
			}
		}
	}
	return JobStanding{
		Kind:     StandingKnown,
		Standing: factsFromResult(r.status, result).withRound(r.nextRound, r.nextRefused).standing(),
	}
}
