package workeroutcomes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// SessionWorkerRoundRow extends WorkerRoundFact with the child session ID
// needed by watch state snapshots for open decision lookups.
type SessionWorkerRoundRow struct {
	Fact           WorkerRoundFact
	ChildSessionID string
}

// RoundQuerier is the minimal SQL query interface satisfied by *sql.DB and *db.Store.
type RoundQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// QuerySessionWorkerRoundRows reads every worker round of a coordinator session
// directly from worker records (worker_jobs, worker_rounds, workers,
// worker_results, worker_result_dispositions).
func QuerySessionWorkerRoundRows(ctx context.Context, sqlDB RoundQuerier, sessionID string) ([]SessionWorkerRoundRow, error) {
	if sqlDB == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	rows, err := sqlDB.QueryContext(ctx,
		`SELECT j.id,
		        COALESCE(j.child_session_id, ''),
		        COALESCE(j.agent_type, ''),
		        j.status,
		        COALESCE(j.merge_status, ''),
		        CASE WHEN json_extract(j.scope_json, '$.mode') = 'write' THEN 1 ELSE 0 END,
		        COALESCE(j.result_json, ''),
		        COALESCE(r.worker_id, ''),
		        COALESCE(w.name, ''),
		        COALESCE(w.closed_at, ''),
		        COALESCE(r.ordinal, 0),
		        COALESCE(r.settled_at, ''),
		        COALESCE(r.checkpoint_id, ''),
		        COALESCE(r.next_round, 0),
		        COALESCE(r.next_refused, ''),
		        COALESCE(res.id, ''),
		        COALESCE(d.accounted_at, ''),
		        COALESCE(d.change_state, '')
		   FROM worker_jobs j
		   LEFT JOIN worker_rounds r ON r.job_id = j.id
		   LEFT JOIN workers w ON w.id = r.worker_id
		   LEFT JOIN worker_results res ON res.worker_job_id = j.id
		   LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
		  WHERE j.parent_session_id = ?
		  ORDER BY j.created_at DESC, j.id DESC`,
		strings.TrimSpace(sessionID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []SessionWorkerRoundRow
	for rows.Next() {
		var (
			id, child, agentType, status, mergeStatus, resultJSON string
			writeScope                                            int
			workerRecordID, workerName                            string
			closedAt                                              string
			ordinal, nextRound                                    int
			settledAt, checkpointID, nextRefused                  string
			resultID, accountedAt, changeState                    string
		)
		if err := rows.Scan(
			&id, &child, &agentType, &status, &mergeStatus, &writeScope, &resultJSON,
			&workerRecordID, &workerName, &closedAt,
			&ordinal, &settledAt, &checkpointID, &nextRound, &nextRefused,
			&resultID, &accountedAt, &changeState,
		); err != nil {
			return nil, err
		}
		var parsedResult *api.WorkerResult
		if strings.TrimSpace(resultJSON) != "" {
			parsedResult = &api.WorkerResult{}
			if err := json.Unmarshal([]byte(resultJSON), parsedResult); err != nil {
				return nil, fmt.Errorf("%w: decode the result of worker job %s: %w", ErrResultStandingUnknown, id, err)
			}
		}
		jobStatus := api.WorkerStatus(strings.TrimSpace(status))
		out = append(out, SessionWorkerRoundRow{
			ChildSessionID: strings.TrimSpace(child),
			Fact: WorkerRoundFact{
				WorkerRecordID:    strings.TrimSpace(workerRecordID),
				WorkerHandle:      strings.TrimSpace(workerName),
				WorkerClosed:      strings.TrimSpace(closedAt) != "",
				JobID:             strings.TrimSpace(id),
				Round:             ordinal,
				AgentType:         strings.TrimSpace(agentType),
				Settled:           strings.TrimSpace(settledAt) != "",
				JobStatus:         jobStatus,
				ResultID:          strings.TrimSpace(resultID),
				CheckpointID:      strings.TrimSpace(checkpointID),
				Result:            parsedResult,
				NextRound:         nextRound,
				NextRefused:       api.WorkerRoundNextRefused(strings.TrimSpace(nextRefused)),
				Accounted:         strings.TrimSpace(accountedAt) != "",
				ChangeState:       strings.TrimSpace(changeState),
				WriteScope:        writeScope != 0,
				MergeStatus:       api.WorkerMergeStatus(strings.TrimSpace(mergeStatus)),
				HasPendingOverlay: jobStatus == api.WorkerStatusComplete && strings.TrimSpace(mergeStatus) == string(api.WorkerMergeStatusPending),
			},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// QuerySessionWorkerRounds returns the WorkerRoundFact slice for sessionID.
func QuerySessionWorkerRounds(ctx context.Context, sqlDB RoundQuerier, sessionID string) ([]WorkerRoundFact, error) {
	rows, err := QuerySessionWorkerRoundRows(ctx, sqlDB, sessionID)
	if err != nil {
		return nil, err
	}
	facts := make([]WorkerRoundFact, len(rows))
	for i := range rows {
		facts[i] = rows[i].Fact
	}
	return facts, nil
}
