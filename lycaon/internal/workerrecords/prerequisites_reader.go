package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// DeclaredPrerequisite is one job another job was told to wait for.
type DeclaredPrerequisite struct {
	WaitingJobID  string
	ProducerJobID string
	// Base reports that the waiting job's workspace starts from the producer's result.
	Base bool
	// Started reports that the waiting job began, which the host allows only
	// once every producer it was told to wait for is ready.
	Started bool
}

// ReadDeclaredPrerequisitesTx reads the prerequisites declared by the jobs
// the actor may see: a coordinator's workers' jobs, or a worker's own. A
// producer declared both ways is one base prerequisite.
func ReadDeclaredPrerequisitesTx(ctx context.Context, tx *sql.Tx, actorSessionID string, isWorker bool) ([]DeclaredPrerequisite, error) {
	if tx == nil {
		return nil, errors.New("workerrecords: read transaction required")
	}
	actorSessionID = strings.TrimSpace(actorSessionID)
	if actorSessionID == "" {
		return nil, nil
	}
	scope := "j.parent_session_id"
	if isWorker {
		scope = "j.child_session_id"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT waiting, producer, MAX(base), MAX(started) FROM (
			SELECT j.id AS waiting, p.prerequisite_id AS producer, 0 AS base, COALESCE(j.started_at, '') != '' AS started
			FROM worker_jobs j JOIN worker_prerequisites p ON p.worker_job_id = j.id
			WHERE `+scope+` = ?1
			UNION ALL
			SELECT j.id, json_extract(NULLIF(j.scope_json, ''), '$.base_overlay_id'), 1, COALESCE(j.started_at, '') != ''
			FROM worker_jobs j
			WHERE `+scope+` = ?1 AND COALESCE(json_extract(NULLIF(j.scope_json, ''), '$.base_overlay_id'), '') != ''
		)
		GROUP BY waiting, producer
		ORDER BY waiting, producer`, actorSessionID)
	if err != nil {
		return nil, fmt.Errorf("read declared prerequisites: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []DeclaredPrerequisite
	for rows.Next() {
		var p DeclaredPrerequisite
		if err := rows.Scan(&p.WaitingJobID, &p.ProducerJobID, &p.Base, &p.Started); err != nil {
			return nil, fmt.Errorf("scan declared prerequisite: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ReadProducerResultsTx reads the round that answers for each prerequisite,
// keyed by the declared producer job. A producer that has since run more rounds
// is judged on its latest, as admission judges it; a base stays the result it
// names.
func ReadProducerResultsTx(ctx context.Context, tx *sql.Tx, declared []DeclaredPrerequisite) (map[DeclaredPrerequisite]WorkerResultRow, error) {
	answering := make(map[DeclaredPrerequisite]string, len(declared))
	ids := map[string]bool{}
	for _, p := range declared {
		job := p.ProducerJobID
		if !p.Base {
			err := tx.QueryRowContext(ctx, `
				SELECT latest.job_id FROM worker_rounds declared
				JOIN worker_rounds latest ON latest.worker_id = declared.worker_id
				WHERE declared.job_id = ? ORDER BY latest.ordinal DESC LIMIT 1`, job).Scan(&job)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("read a prerequisite's latest round: %w", err)
			}
		}
		answering[p], ids[job] = job, true
	}
	byJob, err := resultsByJob(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[DeclaredPrerequisite]WorkerResultRow, len(answering))
	for p, job := range answering {
		if row, ok := byJob[job]; ok {
			out[p] = row
		}
	}
	return out, nil
}

// ReadDeclaredProducersTx reads the jobs named as prerequisites by a worker's
// own jobs, which it may follow from its dependency rows.
func ReadDeclaredProducersTx(ctx context.Context, tx *sql.Tx, workerSessionID, jobID string) ([]WorkerResultRow, error) {
	declared, err := ReadDeclaredPrerequisitesTx(ctx, tx, workerSessionID, true)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, p := range declared {
		if jobID == "" || jobID == p.ProducerJobID {
			ids[p.ProducerJobID] = true
		}
	}
	byJob, err := resultsByJob(ctx, tx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]WorkerResultRow, 0, len(byJob))
	for _, p := range declared {
		if row, ok := byJob[p.ProducerJobID]; ok && row.ChildSessionID != workerSessionID {
			out = append(out, row)
			delete(byJob, p.ProducerJobID)
		}
	}
	return out, nil
}

func resultsByJob(ctx context.Context, tx *sql.Tx, ids map[string]bool) (map[string]WorkerResultRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	list := make([]string, 0, len(ids))
	for id := range ids {
		list = append(list, id)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	rows, err := queryWorkerResults(ctx, tx, `j.id IN (SELECT value FROM json_each(?))`, string(raw))
	if err != nil {
		return nil, err
	}
	out := make(map[string]WorkerResultRow, len(rows))
	for _, row := range rows {
		out[row.JobID] = row
	}
	return out, nil
}
