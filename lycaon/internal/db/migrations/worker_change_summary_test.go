package migrations_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	_ "modernc.org/sqlite"
)

func TestWorkerChangeSummaryBackfillAndPreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	xmlEscapedEnvelope := "<task state=\"complete\">\n  <proof_json>{\n  &#34;changed_paths&#34;: [&#34;legacy/only.go&#34;]\n}</proof_json>\n</task>"
	userPastedProse := `Please review this example: <proof_json>{"changed_paths":["user/pasted.go"]}</proof_json>`
	workerSummaryJSON := `{"worker_id":"w1","envelope":"` + strings.ReplaceAll(strings.ReplaceAll(xmlEscapedEnvelope, `"`, `\"`), "\n", `\n`) + `"}`
	toolResultProseOnly := `{"tool":"task","content":"` + strings.ReplaceAll(strings.ReplaceAll(xmlEscapedEnvelope, `"`, `\"`), "\n", `\n`) + `"}`
	toolResultWithTypedReport := `{"tool":"worker_cancel","big_id":9007199254740993,"content":"` + strings.ReplaceAll(strings.ReplaceAll(xmlEscapedEnvelope, `"`, `\"`), "\n", `\n`) + `","change_report":{"rev":9223372036854775807,"changed_paths":["cmd/app/main.go"]}}`
	modernResultJSON := `{"summary":"already modern","change_report":{"changed_paths":["old/ignored.go"],"changed":{"files":1,"sample":["modern/kept.go"]}}}`

	setup := []string{
		`CREATE TABLE worker_jobs (id TEXT PRIMARY KEY, result_json TEXT, scope_json TEXT, files_json TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, content TEXT, tool_result_json TEXT, worker_summary_json TEXT)`,
		`INSERT INTO worker_jobs VALUES ('job-1', '{"summary":"ok","big_int":9007199254740993,"change_report":{"nested_int":9223372036854775807,"changed_paths":["src/a.go","src/b.go","docs/readme.md"]}}', '{"mode":"write","paths":["src/**"]}', '')`,
		`INSERT INTO worker_jobs VALUES ('job-empty', '{"change_report":{"changed_paths":[" ","./","."]}}', '', '')`,
		`INSERT INTO messages VALUES ('msg-empty', '', '{"change_report":{"changed_paths":[""]}}', '')`,
		`INSERT INTO worker_jobs VALUES ('job-modern', '` + modernResultJSON + `', '', '')`,
		`INSERT INTO messages VALUES ('msg-prose', '` + userPastedProse + `', '', '` + workerSummaryJSON + `')`,
		`INSERT INTO messages VALUES ('msg-tr-prose', 'ordinary text', '` + toolResultProseOnly + `', '')`,
		`INSERT INTO messages VALUES ('msg-tr-typed', 'cancel text', '` + toolResultWithTypedReport + `', '')`,
	}
	for _, s := range setup {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("setup %q: %v", s, err)
		}
	}

	part := migrations.WorkerChangeSummary()

	// Write estimate must account for both typed populations,
	// not prose-only rows.
	est, err := part.Writes(ctx, db, 0)
	if err != nil {
		t.Fatalf("Writes estimate: %v", err)
	}
	if est < 2*4*4096 {
		t.Fatalf("Writes estimate = %d, expected both worker_jobs and tool_result_json populations", est)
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

	for _, query := range []string{
		`SELECT result_json FROM worker_jobs WHERE id = 'job-empty'`,
		`SELECT tool_result_json FROM messages WHERE id = 'msg-empty'`,
	} {
		var carrier string
		testutil.FailErr(t, "read normalized change report", db.QueryRowContext(ctx, query).Scan(&carrier))
		var typed struct {
			Report struct {
				Paths   []string       `json:"changed_paths"`
				Changed map[string]any `json:"changed"`
			} `json:"change_report"`
		}
		if err := json.Unmarshal([]byte(carrier), &typed); err != nil || len(typed.Report.Paths) == 0 ||
			typed.Report.Changed == nil || len(typed.Report.Changed) != 0 {
			t.Fatalf("missing or nonempty zero-file summary in %s: %v", carrier, err)
		}
	}

	// 1. Verify worker_jobs.result_json backfill + 64-bit numeric fidelity.
	var resultJSON string
	if err := db.QueryRowContext(ctx, `SELECT result_json FROM worker_jobs WHERE id = 'job-1'`).Scan(&resultJSON); err != nil {
		t.Fatalf("query job-1: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(resultJSON))
	dec.UseNumber()
	var parsedJob map[string]any
	if err := dec.Decode(&parsedJob); err != nil {
		t.Fatalf("decode job-1 result_json: %v", err)
	}
	if got := parsedJob["big_int"].(json.Number).String(); got != "9007199254740993" {
		t.Fatalf("big_int lost precision: got %s, want 9007199254740993", got)
	}
	crMap := parsedJob["change_report"].(map[string]any)
	if got := crMap["nested_int"].(json.Number).String(); got != "9223372036854775807" {
		t.Fatalf("nested_int lost precision: got %s, want 9223372036854775807", got)
	}
	var res api.WorkerResult
	if err := json.Unmarshal([]byte(resultJSON), &res); err != nil {
		t.Fatalf("unmarshal WorkerResult: %v", err)
	}
	// Legacy reports list files only, so no changed directory entry is counted.
	if res.ChangeReport == nil || res.ChangeReport.Changed == nil || res.ChangeReport.Changed.Files != 3 || res.ChangeReport.Changed.Directories != 0 || len(res.ChangeReport.Changed.Groups) != 2 {
		t.Fatalf("job-1 changed summary = %+v, want files=3 directories=0 groups=2", res.ChangeReport)
	}

	// 2. Modern summary is preserved byte-for-byte over legacy changed_paths.
	var modernGot string
	if err := db.QueryRowContext(ctx, `SELECT result_json FROM worker_jobs WHERE id = 'job-modern'`).Scan(&modernGot); err != nil {
		t.Fatalf("query job-modern: %v", err)
	}
	if modernGot != modernResultJSON {
		t.Fatalf("modern result_json was mutated:\ngot:  %s\nwant: %s", modernGot, modernResultJSON)
	}

	// 3. Historical prose, worker_summary_json.envelope, and prose-only tool_result_json
	// remain byte-for-byte identical.
	var contentGot, wsGot string
	if err := db.QueryRowContext(ctx, `SELECT content, worker_summary_json FROM messages WHERE id = 'msg-prose'`).Scan(&contentGot, &wsGot); err != nil {
		t.Fatalf("query msg-prose: %v", err)
	}
	if contentGot != userPastedProse {
		t.Fatalf("user-pasted content mutated:\ngot:  %q\nwant: %q", contentGot, userPastedProse)
	}
	if wsGot != workerSummaryJSON {
		t.Fatalf("worker_summary_json mutated:\ngot:  %q\nwant: %q", wsGot, workerSummaryJSON)
	}
	var trProseGot string
	if err := db.QueryRowContext(ctx, `SELECT tool_result_json FROM messages WHERE id = 'msg-tr-prose'`).Scan(&trProseGot); err != nil {
		t.Fatalf("query msg-tr-prose: %v", err)
	}
	if trProseGot != toolResultProseOnly {
		t.Fatalf("prose-only tool_result_json mutated:\ngot:  %q\nwant: %q", trProseGot, toolResultProseOnly)
	}

	// 4. Typed tool_result_json gets changed backfilled while preserving decoded
	// envelope string identity and 64-bit integer precision.
	var trTypedGot string
	if err := db.QueryRowContext(ctx, `SELECT tool_result_json FROM messages WHERE id = 'msg-tr-typed'`).Scan(&trTypedGot); err != nil {
		t.Fatalf("query msg-tr-typed: %v", err)
	}
	trDec := json.NewDecoder(strings.NewReader(trTypedGot))
	trDec.UseNumber()
	var parsedTR map[string]any
	if err := trDec.Decode(&parsedTR); err != nil {
		t.Fatalf("decode msg-tr-typed: %v", err)
	}
	if got := parsedTR["big_id"].(json.Number).String(); got != "9007199254740993" {
		t.Fatalf("tool_result big_id lost precision: got %s", got)
	}
	if got := parsedTR["content"].(string); got != xmlEscapedEnvelope {
		t.Fatalf("tool_result decoded content string changed:\ngot:  %q\nwant: %q", got, xmlEscapedEnvelope)
	}
	trCR := parsedTR["change_report"].(map[string]any)
	if got := trCR["rev"].(json.Number).String(); got != "9223372036854775807" {
		t.Fatalf("tool_result change_report.rev lost precision: got %s", got)
	}
	if trCR["changed"] == nil {
		t.Fatalf("msg-tr-typed missing backfilled change_report.changed: %s", trTypedGot)
	}
	var typedMsg struct {
		ChangeReport api.WorkerChangeReport `json:"change_report"`
	}
	testutil.FailErr(t, "unmarshal msg-tr-typed report", json.Unmarshal([]byte(trTypedGot), &typedMsg))
	if typedMsg.ChangeReport.Changed == nil || typedMsg.ChangeReport.Changed.Files != 1 {
		t.Fatalf("msg-tr-typed changed summary = %+v, want files=1", typedMsg.ChangeReport.Changed)
	}
}

func TestWorkerChangeSummaryMalformedTypedInputNoPartialWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = db.Close() }()

	origValid := `{"summary":"ok","change_report":{"changed_paths":["a.go"]}}`
	origMalformed := `{"summary":"bad","change_report":{"changed_paths":[123]}}`
	setup := []string{
		`CREATE TABLE worker_jobs (id TEXT PRIMARY KEY, result_json TEXT, scope_json TEXT, files_json TEXT)`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, content TEXT, tool_result_json TEXT, worker_summary_json TEXT)`,
		`INSERT INTO worker_jobs VALUES ('job-1', '` + origValid + `', '', '')`,
		`INSERT INTO worker_jobs VALUES ('job-2', '` + origMalformed + `', '', '')`,
	}
	for _, s := range setup {
		if _, err := db.ExecContext(ctx, s); err != nil {
			t.Fatalf("setup: %v", err)
		}
	}

	part := migrations.WorkerChangeSummary()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if err := part.Apply(ctx, tx); err == nil {
		_ = tx.Rollback()
		t.Fatal("expected Apply to fail on malformed non-string changed_paths element")
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	var got1, got2 string
	if err := db.QueryRowContext(ctx, `SELECT result_json FROM worker_jobs WHERE id = 'job-1'`).Scan(&got1); err != nil {
		t.Fatalf("read job-1: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT result_json FROM worker_jobs WHERE id = 'job-2'`).Scan(&got2); err != nil {
		t.Fatalf("read job-2: %v", err)
	}
	if got1 != origValid || got2 != origMalformed {
		t.Fatalf("partial write survived rollback: job-1=%s job-2=%s", got1, got2)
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
