package workeroutcomes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrResultStandingUnknown reports a job whose records do not establish its result's standing.
var ErrResultStandingUnknown = errors.New("worker result standing unknown")

// resultFacts are the recorded facts a standing is derived from.
type resultFacts struct {
	jobStatus  api.WorkerStatus
	status     api.WorkerSummaryStatus
	legStatus  string
	provenance api.WorkerResultProvenance
}

// factsFromResult reads the facts a stored result carries.
func factsFromResult(jobStatus api.WorkerStatus, result *api.WorkerResult) resultFacts {
	facts := resultFacts{jobStatus: jobStatus}
	if result == nil {
		return facts
	}
	facts.status = api.WorkerSummaryStatus(strings.TrimSpace(result.Status))
	facts.provenance = result.Provenance
	if result.CompletionReport != nil {
		facts.legStatus = string(result.CompletionReport.LegStatus)
	}
	return facts.normalized()
}

func (f resultFacts) normalized() resultFacts {
	f.legStatus = strings.ToLower(strings.TrimSpace(f.legStatus))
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
// prove that the worker was stopped or finished goes to the coordinator.
func (f resultFacts) standing() workerstate.ResultStanding {
	awaitsDecision := f.status == api.WorkerSummaryStatusNeedsDecision || f.status == api.WorkerSummaryStatusHeld
	switch {
	case awaitsDecision && f.jobStatus != api.WorkerStatusCanceled:
		return workerstate.StandingNeedsCoordinator
	case f.jobStatus == api.WorkerStatusCanceled || (f.jobStatus != api.WorkerStatusFailed && f.status == api.WorkerSummaryStatusCanceled):
		return workerstate.StandingStopped
	case f.finishedAssignment():
		return workerstate.StandingComplete
	}
	return workerstate.StandingNeedsCoordinator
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
func TaskResultStanding(task *api.WorkerTask) workerstate.ResultStanding {
	if task == nil {
		return workerstate.StandingNeedsCoordinator
	}
	return factsFromResult(task.Status, task.Result).standing()
}

// ResultStandings reads, in tx, the standing of every finished job in jobIDs, earlier rounds
// included. A job still running is left out. A job that does not exist, and a finished one whose
// records cannot answer, is left out too and named in an ErrResultStandingUnknown beside the
// standings of the others.
func ResultStandings(ctx context.Context, tx *sql.Tx, jobIDs []string) (map[string]workerstate.ResultStanding, error) {
	out := make(map[string]workerstate.ResultStanding, len(jobIDs))
	if len(jobIDs) == 0 {
		return out, nil
	}
	encoded, err := json.Marshal(jobIDs)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT wanted.value, COALESCE(j.status, ''), COALESCE(j.result_json, ''),
		       r.job_id IS NOT NULL, r.settled_at IS NOT NULL
		  FROM json_each(?) AS wanted
		  LEFT JOIN worker_jobs j ON j.id = wanted.value
		  LEFT JOIN worker_rounds r ON r.job_id = j.id`, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("read worker result standings: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var unknown []error
	for rows.Next() {
		var row standingRow
		if err := rows.Scan(&row.jobID, &row.status, &row.resultJSON, &row.hasRound, &row.settled); err != nil {
			return nil, fmt.Errorf("scan worker result standing: %w", err)
		}
		standing, finished, err := row.standing()
		if err != nil {
			unknown = append(unknown, err)
			continue
		}
		if finished {
			out[row.jobID] = standing
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read worker result standings: %w", err)
	}
	return out, errors.Join(unknown...)
}

type standingRow struct {
	jobID      string
	status     api.WorkerStatus
	resultJSON string
	hasRound   bool
	settled    bool
}

func (r standingRow) standing() (standing workerstate.ResultStanding, finished bool, err error) {
	switch r.status {
	case api.WorkerStatusPending, api.WorkerStatusRunning, api.WorkerStatusWaiting, api.WorkerStatusHeld:
		return "", false, nil
	case api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
	default:
		return "", false, fmt.Errorf("%w: job %s has status %q", ErrResultStandingUnknown, r.jobID, r.status)
	}
	if r.hasRound && !r.settled {
		return "", false, fmt.Errorf("%w: job %s finished but its round is not settled", ErrResultStandingUnknown, r.jobID)
	}
	var result *api.WorkerResult
	if strings.TrimSpace(r.resultJSON) != "" {
		result = &api.WorkerResult{}
		if err := json.Unmarshal([]byte(r.resultJSON), result); err != nil {
			return "", false, fmt.Errorf("%w: job %s: %w", ErrResultStandingUnknown, r.jobID, err)
		}
	}
	return factsFromResult(r.status, result).standing(), true, nil
}
