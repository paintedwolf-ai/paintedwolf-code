package migrations_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerChangeSummaryMigrationBackfillsCarriers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	stmts := []string{
		`CREATE TABLE worker_jobs (id TEXT PRIMARY KEY, result_json TEXT NOT NULL, scope_json TEXT, files_json TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, content TEXT NOT NULL, tool_result_json TEXT NOT NULL)`,
		`INSERT INTO worker_jobs VALUES ('job-1', '{"status":"complete","change_report":{"changed_paths":["src/a.go","src/b.go"],"workspace_dirty":true}}', '{"paths":["src/**"]}', '[]')`,
		`INSERT INTO messages VALUES ('msg-1', 'done <proof_json>{"changed_paths":["pkg/x.go"],"workspace_dirty":true}</proof_json>', '')`,
		`INSERT INTO messages VALUES ('msg-2', '', '{"change_report":{"changed_paths":["cmd/main.go"]}}')`,
	}
	for _, s := range stmts {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("seed %q: %v", s, err)
		}
	}

	part := migrations.WorkerChangeSummary()
	if est, err := part.Writes(ctx, db, 0); err != nil || est == 0 {
		t.Fatalf("Writes() = (%d, %v), want > 0, nil", est, err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := part.Apply(ctx, tx); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := part.Validate(ctx, tx); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	var resultJSON string
	if err := db.QueryRowContext(ctx, `SELECT result_json FROM worker_jobs WHERE id = 'job-1'`).Scan(&resultJSON); err != nil {
		t.Fatalf("read worker_jobs: %v", err)
	}
	var res api.WorkerResult
	if err := json.Unmarshal([]byte(resultJSON), &res); err != nil {
		t.Fatalf("unmarshal worker_jobs.result_json: %v", err)
	}
	if res.ChangeReport == nil || res.ChangeReport.Changed == nil || res.ChangeReport.Changed.Files != 2 {
		t.Fatalf("worker_jobs change_report.changed = %+v, want files=2", res.ChangeReport)
	}

	var content string
	if err := db.QueryRowContext(ctx, `SELECT content FROM messages WHERE id = 'msg-1'`).Scan(&content); err != nil {
		t.Fatalf("read msg-1: %v", err)
	}
	if strings.Contains(content, "changed_paths") || !strings.Contains(content, `"changed"`) {
		t.Fatalf("msg-1 content not rewritten: %s", content)
	}

	var toolResultJSON string
	if err := db.QueryRowContext(ctx, `SELECT tool_result_json FROM messages WHERE id = 'msg-2'`).Scan(&toolResultJSON); err != nil {
		t.Fatalf("read msg-2: %v", err)
	}
	if !strings.Contains(toolResultJSON, `"changed"`) {
		t.Fatalf("msg-2 tool_result_json missing changed summary: %s", toolResultJSON)
	}
}

func TestScanFindingLedgerViewConstrainsCoverageAndNoNull(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	setup := []string{
		`CREATE TABLE scan_series (canonical_path TEXT, scanner_id TEXT, last_completed_at TEXT, last_covered_execution_fingerprint TEXT)`,
		`CREATE TABLE scan_finding_ledger (
			canonical_path TEXT, scanner_id TEXT, fingerprint TEXT, state TEXT, level TEXT, level_rank INT,
			kind TEXT, rule_id TEXT, message TEXT, uri TEXT, start_line INT, advisory_ids TEXT, hint_code TEXT,
			first_seen_at TEXT, first_scan_id TEXT, first_snapshot_id TEXT, last_event_at TEXT, last_scan_id TEXT,
			observations INT, left_target_kind TEXT NOT NULL DEFAULT '', left_coverage TEXT NOT NULL DEFAULT '', left_execution TEXT NOT NULL DEFAULT '', finding_json TEXT,
			ignore_entry_id TEXT, ignore_reason TEXT, ignore_matched_on TEXT, ignore_justification TEXT, ignore_expires TEXT
		)`,
		`INSERT INTO scan_series VALUES ('/repo', 'sast', '2026-01-01T00:00:00Z', 'fp1')`,
	}
	for _, s := range setup {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}

	part := migrations.ScanFindingLedgerView()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := part.Apply(ctx, tx); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if err := part.Validate(ctx, tx); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	cases := []struct {
		cov  string
		want string
	}{
		{string(api.ScanCoverageComplete), "fixed"},
		{string(api.ScanCoverageBounded), "not_observed"},
		{string(api.ScanCoveragePartial), "not_observed"},
		{string(api.ScanCoverageUnavailable), "unverified"},
		{"", "unverified"},
	}
	for i, tc := range cases {
		fp := "fp-" + tc.cov
		if _, err := db.ExecContext(ctx, `INSERT INTO scan_finding_ledger VALUES (
			'/repo', 'sast', ?, 'fixed', 'high', 1, '', '', '', '', 0, '', '', '', '', '', '', '', 1,
			'full', ?, 'fp1', '{}', '', '', '', '', ''
		)`, fp, tc.cov); err != nil {
			t.Fatalf("insert case %d: %v", i, err)
		}
		var state string
		if err := db.QueryRowContext(ctx, `SELECT ledger_state FROM scan_finding_ledger_view WHERE fingerprint = ?`, fp).Scan(&state); err != nil {
			t.Fatalf("query case %q: %v", tc.cov, err)
		}
		if state != tc.want {
			t.Fatalf("coverage %q: got %q, want %q", tc.cov, state, tc.want)
		}
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO scan_finding_ledger VALUES (
		'/repo', 'sast', 'fp-unknown', 'fixed', 'high', 1, '', '', '', '', 0, '', '', '', '', '', '', '', 1,
		'full', 'future_unknown_coverage', 'fp1', '{}', '', '', '', '', ''
	)`); err == nil {
		t.Fatal("expected CHECK constraint to reject unknown left_coverage")
	}
}

func TestScanFindingLedgerViewRefusesUnknownExistingCoverage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	setup := []string{
		`CREATE TABLE scan_series (canonical_path TEXT, scanner_id TEXT, last_completed_at TEXT, last_covered_execution_fingerprint TEXT)`,
		`CREATE TABLE scan_finding_ledger (
			canonical_path TEXT, scanner_id TEXT, fingerprint TEXT, state TEXT, level TEXT, level_rank INT,
			kind TEXT, rule_id TEXT, message TEXT, uri TEXT, start_line INT, advisory_ids TEXT, hint_code TEXT,
			first_seen_at TEXT, first_scan_id TEXT, first_snapshot_id TEXT, last_event_at TEXT, last_scan_id TEXT,
			observations INT, left_target_kind TEXT NOT NULL DEFAULT '', left_coverage TEXT NOT NULL DEFAULT '', left_execution TEXT NOT NULL DEFAULT '', finding_json TEXT,
			ignore_entry_id TEXT, ignore_reason TEXT, ignore_matched_on TEXT, ignore_justification TEXT, ignore_expires TEXT
		)`,
		`INSERT INTO scan_series VALUES ('/repo', 'sast', '2026-01-01T00:00:00Z', 'fp1')`,
		`INSERT INTO scan_finding_ledger VALUES (
			'/repo', 'sast', 'fp-bad', 'fixed', 'high', 1, '', '', '', '', 0, '', '', '', '', '', '', '', 1,
			'full', 'future_unknown_coverage', 'fp1', '{}', '', '', '', '', ''
		)`,
	}
	for _, s := range setup {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}

	part := migrations.ScanFindingLedgerView()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := part.Apply(ctx, tx); err == nil {
		_ = tx.Rollback()
		t.Fatal("expected Apply to refuse unknown pre-existing left_coverage")
	}
	_ = tx.Rollback()

	var cov string
	if err := db.QueryRowContext(ctx, `SELECT left_coverage FROM scan_finding_ledger WHERE fingerprint = 'fp-bad'`).Scan(&cov); err != nil {
		t.Fatalf("verify older row preserved: %v", err)
	}
	if cov != "future_unknown_coverage" {
		t.Fatalf("older row mutated: got %q", cov)
	}
}
