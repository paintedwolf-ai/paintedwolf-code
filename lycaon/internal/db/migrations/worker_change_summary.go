package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

//go:embed worker_change_summary.go
var workerChangeSummaryImplementation []byte

const (
	migratedMaxChangedPathSample       = 24
	migratedMaxChangedPathGroups       = 12
	migratedMaxChangedPathSummaryBytes = 4096
)

// WorkerChangeSummary backfills bounded ChangedPathSummary objects on stored
// worker_jobs.result_json change reports, message <proof_json> envelopes, and
// message tool_result_json change reports that only persisted changed_paths.
func WorkerChangeSummary() Part {
	return Part{
		Source:   workerChangeSummaryImplementation,
		Apply:    migrateWorkerChangeSummary,
		Validate: validateWorkerChangeSummary,
		Writes:   workerChangeSummaryWrites,
	}
}

func migrateWorkerChangeSummary(ctx context.Context, tx *sql.Tx) error {
	if err := migrateWorkerJobChangeSummaries(ctx, tx); err != nil {
		return err
	}
	if err := migrateMessageProofSummaries(ctx, tx); err != nil {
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

func backfillResultJSONChanged(resultJSON, scopeJSON, filesJSON string) (string, bool, error) {
	var top map[string]any
	if err := json.Unmarshal([]byte(resultJSON), &top); err != nil {
		return "", false, err
	}
	cr, ok := top["change_report"].(map[string]any)
	if !ok || cr == nil {
		return "", false, nil
	}
	if existing, ok := cr["changed"]; ok && existing != nil {
		return "", false, nil
	}
	paths := stringSliceFromAny(cr["changed_paths"])
	if len(paths) == 0 {
		return "", false, nil
	}
	summary := summarizeMigratedPaths(paths, migratedSuggestedPaths(scopeJSON, filesJSON))
	if summary.Empty() {
		return "", false, nil
	}
	cr["changed"] = summary
	top["change_report"] = cr
	raw, err := json.Marshal(top)
	if err != nil {
		return "", false, err
	}
	return string(raw), true, nil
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

func migrateMessageProofSummaries(ctx context.Context, tx *sql.Tx) error {
	after, started := "", false
	for {
		batch, err := readMessageProofBatch(ctx, tx, started, after)
		if err != nil || len(batch) == 0 {
			return err
		}
		for _, row := range batch {
			updated, changed, err := rewriteProofJSONContent(row.content)
			if err != nil {
				return fmt.Errorf("messages %s proof_json: %w", row.id, err)
			}
			if changed {
				if _, err := tx.ExecContext(ctx, `UPDATE messages SET content = ? WHERE id = ?`, updated, row.id); err != nil {
					return err
				}
			}
		}
		after, started = batch[len(batch)-1].id, true
	}
}

type messageContentRow struct {
	id      string
	content string
}

func readMessageProofBatch(ctx context.Context, tx *sql.Tx, started bool, after string) (out []messageContentRow, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, content FROM messages
WHERE content LIKE '%<proof_json>%' AND content LIKE '%changed_paths%'
  AND (? = 0 OR id > ?) ORDER BY id LIMIT 256`, started, after)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r messageContentRow
		if err := rows.Scan(&r.id, &r.content); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func rewriteProofJSONContent(content string) (string, bool, error) {
	const openTag, closeTag = "<proof_json>", "</proof_json>"
	start := strings.Index(content, openTag)
	if start < 0 {
		return content, false, nil
	}
	bodyStart := start + len(openTag)
	endRel := strings.Index(content[bodyStart:], closeTag)
	if endRel < 0 {
		return content, false, nil
	}
	body := strings.TrimSpace(content[bodyStart : bodyStart+endRel])
	var obj map[string]any
	if err := json.Unmarshal([]byte(body), &obj); err != nil {
		return content, false, nil
	}
	rawPaths, hasLegacy := obj["changed_paths"]
	if !hasLegacy {
		return content, false, nil
	}
	if _, hasChanged := obj["changed"]; !hasChanged {
		paths := stringSliceFromAny(rawPaths)
		if summary := summarizeMigratedPaths(paths, nil); !summary.Empty() {
			obj["changed"] = summary
		}
	}
	delete(obj, "changed_paths")
	raw, err := json.Marshal(obj)
	if err != nil {
		return "", false, err
	}
	return content[:bodyStart] + string(raw) + content[bodyStart+endRel:], true, nil
}

const toolResultMissingChanged = `tool_result_json != '' AND json_valid(tool_result_json)
  AND json_type(tool_result_json, '$.change_report.changed_paths') = 'array'
  AND json_array_length(tool_result_json, '$.change_report.changed_paths') > 0
  AND json_type(tool_result_json, '$.change_report.changed') IS NULL`

func migrateToolResultChangeSummaries(ctx context.Context, tx *sql.Tx) error {
	after, started := "", false
	for {
		batch, err := readToolResultChangeBatch(ctx, tx, started, after)
		if err != nil || len(batch) == 0 {
			return err
		}
		for _, row := range batch {
			updated, changed, err := backfillResultJSONChanged(row.content, "", "")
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

func readToolResultChangeBatch(ctx context.Context, tx *sql.Tx, started bool, after string) (out []messageContentRow, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, tool_result_json FROM messages
WHERE `+toolResultMissingChanged+` AND (? = 0 OR id > ?) ORDER BY id LIMIT 256`, started, after)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var r messageContentRow
		if err := rows.Scan(&r.id, &r.content); err != nil {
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
	var jobs, msgs, bytes int64
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(length(CAST(result_json AS BLOB)) + 4096), 0)
FROM worker_jobs WHERE `+workerJobMissingChanged).Scan(&jobs, &bytes); err != nil {
		return 0, err
	}
	var msgBytes int64
	if err := store.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(length(CAST(content AS BLOB)) + 4096), 0)
FROM messages WHERE content LIKE '%<proof_json>%' AND content LIKE '%changed_paths%'`).Scan(&msgs, &msgBytes); err != nil {
		return 0, err
	}
	totalBytes := bytes + msgBytes
	if jobs < 0 || msgs < 0 || totalBytes < 0 || uint64(totalBytes) > math.MaxUint64/2 {
		return 0, fmt.Errorf("worker change summary migration write estimate overflows")
	}
	return 2 * uint64(totalBytes), nil
}

func stringSliceFromAny(v any) []string {
	items, ok := v.([]any)
	if !ok || len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func summarizeMigratedPaths(paths, suggested []string) api.ChangedPathSummary {
	seen := make(map[string]struct{}, len(paths))
	kept := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		for strings.HasPrefix(p, "./") {
			p = strings.TrimPrefix(p, "./")
		}
		p = strings.TrimRight(p, "/")
		if p == "" || p == "." {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		kept = append(kept, p)
	}
	if len(kept) == 0 {
		return api.ChangedPathSummary{}
	}
	inScopeFlags := make([]bool, len(kept))
	type groupAcc struct {
		segment  string
		files    int
		inScope  int
		firstIdx int
	}
	groupBySeg := make(map[string]*groupAcc)
	var groupList []*groupAcc
	for idx, p := range kept {
		inScope := false
		for _, pat := range suggested {
			if pathglob.Covers(pat, p) {
				inScope = true
				break
			}
		}
		inScopeFlags[idx] = inScope
		seg := "."
		if i := strings.IndexByte(p, '/'); i > 0 {
			seg = p[:i]
		}
		acc, ok := groupBySeg[seg]
		if !ok {
			acc = &groupAcc{segment: seg, firstIdx: idx}
			groupBySeg[seg] = acc
			groupList = append(groupList, acc)
		}
		acc.files++
		if inScope {
			acc.inScope++
		}
	}
	sort.Slice(groupList, func(i, j int) bool {
		if groupList[i].files != groupList[j].files {
			return groupList[i].files > groupList[j].files
		}
		return groupList[i].firstIdx < groupList[j].firstIdx
	})
	summary := api.ChangedPathSummary{
		Files:              len(kept),
		GroupsOmitted:      len(groupList),
		GroupsOmittedFiles: len(kept),
		Omitted:            len(kept),
	}
	groupBudget := migratedMaxChangedPathSummaryBytes / 4
	for _, acc := range groupList {
		if len(summary.Groups) >= migratedMaxChangedPathGroups {
			break
		}
		g := api.ChangedPathGroup{Segment: acc.segment, Files: acc.files, InScope: acc.inScope}
		candGroups := slices.Concat(summary.Groups, []api.ChangedPathGroup{g})
		if rawGroups, err := json.Marshal(candGroups); err != nil || len(rawGroups) > groupBudget {
			break
		}
		cand := summary
		cand.Groups = candGroups
		cand.GroupsOmitted = len(groupList) - len(candGroups)
		cand.GroupsOmittedFiles -= g.Files
		if raw, err := json.Marshal(cand); err != nil || len(raw) > migratedMaxChangedPathSummaryBytes {
			break
		}
		summary = cand
	}
	candidates := make([]string, 0, len(kept))
	for i, p := range kept {
		if inScopeFlags[i] {
			candidates = append(candidates, p)
		}
	}
	for i, p := range kept {
		if !inScopeFlags[i] {
			candidates = append(candidates, p)
		}
	}
	curBytes := 2
	if curRaw, err := json.Marshal(summary); err == nil {
		curBytes = len(curRaw)
	}
	for _, p := range candidates {
		if len(summary.Sample) >= migratedMaxChangedPathSample {
			break
		}
		if curBytes+len(p)-24 > migratedMaxChangedPathSummaryBytes {
			continue
		}
		cand := summary
		cand.Sample = slices.Concat(summary.Sample, []string{p})
		cand.Omitted = len(kept) - len(cand.Sample)
		raw, err := json.Marshal(cand)
		if err != nil || len(raw) > migratedMaxChangedPathSummaryBytes {
			continue
		}
		summary = cand
		curBytes = len(raw)
	}
	return summary
}
