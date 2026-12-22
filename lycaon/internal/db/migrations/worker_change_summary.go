package migrations

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
)

//go:embed worker_change_summary.go
var workerChangeSummaryImplementation []byte

// WorkerChangeSummary backfills bounded ChangedPathSummary objects on stored
// typed change_report JSON carriers (worker_jobs.result_json and
// messages.tool_result_json) that only persisted changed_paths. Historical
// message content and envelope strings are preserved byte-for-byte.
func WorkerChangeSummary() Part {
	src := make([]byte, 0, len(workerChangeSummaryImplementation)+len(workerChangeSummaryRulesImplementation))
	src = append(src, workerChangeSummaryImplementation...)
	src = append(src, workerChangeSummaryRulesImplementation...)
	return Part{
		Source:   src,
		Apply:    migrateWorkerChangeSummary,
		Validate: validateWorkerChangeSummary,
		Writes:   workerChangeSummaryWrites,
	}
}

func migrateWorkerChangeSummary(ctx context.Context, tx *sql.Tx) error {
	if err := migrateWorkerJobChangeSummaries(ctx, tx); err != nil {
		return err
	}
	return migrateToolResultChangeSummaries(ctx, tx)
}

const workerJobMissingChanged = `result_json != '' AND json_valid(result_json)
  AND json_type(result_json, '$.change_report.changed_paths') = 'array'
  AND json_array_length(result_json, '$.change_report.changed_paths') > 0
  AND json_type(result_json, '$.change_report.changed') IS NULL`

func migrateWorkerJobChangeSummaries(ctx context.Context, tx *sql.Tx) error {
	after, started := "", false
	for {
		batch, err := readWorkerJobChangeBatch(ctx, tx, started, after)
		if err != nil || len(batch) == 0 {
			return err
		}
		for _, row := range batch {
			updated, changed, err := backfillResultJSONChanged(row.resultJSON, row.scopeJSON, row.filesJSON)
			if err != nil {
				return fmt.Errorf("worker_jobs %s: %w", row.id, err)
			}
			if changed {
				if _, err := tx.ExecContext(ctx, `UPDATE worker_jobs SET result_json = ? WHERE id = ?`, updated, row.id); err != nil {
					return err
				}
			}
		}
		after, started = batch[len(batch)-1].id, true
	}
}

type workerJobChangeRow struct {
	id         string
	resultJSON string
	scopeJSON  string
	filesJSON  string
}

func readWorkerJobChangeBatch(ctx context.Context, tx *sql.Tx, started bool, after string) (out []workerJobChangeRow, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, result_json, COALESCE(scope_json, ''), COALESCE(files_json, '')
FROM worker_jobs WHERE `+workerJobMissingChanged+` AND (? = 0 OR id > ?) ORDER BY id LIMIT 256`, started, after)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r workerJobChangeRow
		if err := rows.Scan(&r.id, &r.resultJSON, &r.scopeJSON, &r.filesJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// backfillResultJSONChanged inserts change_report.changed onto a typed JSON
// carrier while preserving all unrelated top-level and change_report fields
// (including 64-bit integer precision) as verbatim json.RawMessage bytes.
func backfillResultJSONChanged(resultJSON, scopeJSON, filesJSON string) (string, bool, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(resultJSON), &top); err != nil {
		return "", false, fmt.Errorf("decode carrier json: %w", err)
	}
	rawCR, ok := top["change_report"]
	if !ok || len(bytes.TrimSpace(rawCR)) == 0 || bytes.Equal(bytes.TrimSpace(rawCR), []byte("null")) {
		return "", false, nil
	}
	var cr map[string]json.RawMessage
	if err := json.Unmarshal(rawCR, &cr); err != nil {
		return "", false, fmt.Errorf("decode change_report: %w", err)
	}
	if existing, hasChanged := cr["changed"]; hasChanged && len(bytes.TrimSpace(existing)) > 0 && !bytes.Equal(bytes.TrimSpace(existing), []byte("null")) {
		return "", false, nil
	}
	rawPaths, hasPaths := cr["changed_paths"]
	if !hasPaths || len(bytes.TrimSpace(rawPaths)) == 0 || bytes.Equal(bytes.TrimSpace(rawPaths), []byte("null")) {
		return "", false, nil
	}
	var paths []string
	if err := json.Unmarshal(rawPaths, &paths); err != nil {
		return "", false, fmt.Errorf("decode change_report.changed_paths: %w", err)
	}
	if len(paths) == 0 {
		return "", false, nil
	}
	summary := summarizeMigratedPaths(paths, migratedSuggestedPaths(scopeJSON, filesJSON))
	// A nonempty legacy list can normalize to zero files. Record the empty
	// summary so validation can distinguish it from an unprocessed carrier.
	summaryRaw, err := json.Marshal(summary)
	if err != nil {
		return "", false, err
	}
	cr["changed"] = summaryRaw
	crRaw, err := json.Marshal(cr)
	if err != nil {
		return "", false, err
	}
	top["change_report"] = crRaw
	out, err := json.Marshal(top)
	if err != nil {
		return "", false, err
	}
	return string(out), true, nil
}

func migratedSuggestedPaths(scopeJSON, filesJSON string) []string {
	if strings.TrimSpace(scopeJSON) != "" {
		var scope struct {
			Paths []string `json:"paths"`
		}
		if json.Unmarshal([]byte(scopeJSON), &scope) == nil && len(scope.Paths) > 0 {
			return scope.Paths
		}
	}
	if strings.TrimSpace(filesJSON) != "" {
		var files []string
		if json.Unmarshal([]byte(filesJSON), &files) == nil && len(files) > 0 {
			return files
		}
	}
	return nil
}

const toolResultMissingChanged = `tool_result_json != '' AND json_valid(tool_result_json)
  AND json_type(tool_result_json, '$.change_report.changed_paths') = 'array'
  AND json_array_length(tool_result_json, '$.change_report.changed_paths') > 0
  AND json_type(tool_result_json, '$.change_report.changed') IS NULL`

type toolResultChangeRow struct {
	id             string
	toolResultJSON string
}

func migrateToolResultChangeSummaries(ctx context.Context, tx *sql.Tx) error {
	after, started := "", false
	for {
		batch, err := readToolResultChangeBatch(ctx, tx, started, after)
		if err != nil || len(batch) == 0 {
			return err
		}
		for _, row := range batch {
			updated, changed, err := backfillResultJSONChanged(row.toolResultJSON, "", "")
			if err != nil {
				return fmt.Errorf("messages %s tool_result_json: %w", row.id, err)
			}
			if changed {
				if _, err := tx.ExecContext(ctx, `UPDATE messages SET tool_result_json = ? WHERE id = ?`, updated, row.id); err != nil {
					return err
				}
			}
		}
		after, started = batch[len(batch)-1].id, true
	}
}

func readToolResultChangeBatch(ctx context.Context, tx *sql.Tx, started bool, after string) (out []toolResultChangeRow, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, tool_result_json FROM messages
WHERE `+toolResultMissingChanged+` AND (? = 0 OR id > ?) ORDER BY id LIMIT 256`, started, after)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r toolResultChangeRow
		if err := rows.Scan(&r.id, &r.toolResultJSON); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func validateWorkerChangeSummary(ctx context.Context, tx *sql.Tx) error {
	var remaining int64
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs WHERE `+workerJobMissingChanged).Scan(&remaining); err != nil {
		return err
	}
	if remaining != 0 {
		return fmt.Errorf("%d worker_jobs still have change_report.changed_paths without changed summary", remaining)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE `+toolResultMissingChanged).Scan(&remaining); err != nil {
		return err
	}
	if remaining != 0 {
		return fmt.Errorf("%d messages still have tool_result_json change_report.changed_paths without changed summary", remaining)
	}
	return nil
}

func workerChangeSummaryWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var jobs, jobBytes int64
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(length(CAST(result_json AS BLOB)) + 4096), 0)
FROM worker_jobs WHERE `+workerJobMissingChanged).Scan(&jobs, &jobBytes); err != nil {
		return 0, err
	}
	var toolResults, toolResultBytes int64
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(length(CAST(tool_result_json AS BLOB)) + 4096), 0)
FROM messages WHERE `+toolResultMissingChanged).Scan(&toolResults, &toolResultBytes); err != nil {
		return 0, err
	}
	if jobs < 0 || jobBytes < 0 || toolResults < 0 || toolResultBytes < 0 ||
		uint64(jobBytes) > math.MaxUint64-uint64(toolResultBytes) {
		return 0, fmt.Errorf("worker change summary migration write estimate overflows")
	}
	totalBytes := uint64(jobBytes) + uint64(toolResultBytes)
	if totalBytes > math.MaxUint64/2 {
		return 0, fmt.Errorf("worker change summary migration write estimate overflows")
	}
	return 2 * totalBytes, nil
}
