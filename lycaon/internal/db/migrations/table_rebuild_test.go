package migrations

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type schemaObjectSnapshot struct {
	typ     string
	name    string
	tblName string
	ddl     string
}

func snapshotSchemaObjects(t *testing.T, db *sql.DB) []schemaObjectSnapshot {
	t.Helper()
	rows, err := db.Query(`SELECT type, name, tbl_name, COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`)
	testutil.FailErr(t, "query sqlite_master", err)
	defer func() { _ = rows.Close() }()
	var objects []schemaObjectSnapshot
	for rows.Next() {
		var item schemaObjectSnapshot
		testutil.FailErr(t, "scan sqlite_master", rows.Scan(&item.typ, &item.name, &item.tblName, &item.ddl))
		objects = append(objects, item)
	}
	testutil.FailErr(t, "iterate sqlite_master", rows.Err())
	return objects
}

func snapshotTableRows(t *testing.T, db *sql.DB, table string) [][]string {
	t.Helper()
	rows, err := db.Query(`SELECT * FROM "` + strings.ReplaceAll(table, `"`, `""`) + `" ORDER BY rowid`)
	testutil.FailErr(t, "query "+table, err)
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	testutil.FailErr(t, "columns "+table, err)
	var out [][]string
	for rows.Next() {
		raw := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		testutil.FailErr(t, "scan "+table, rows.Scan(ptrs...))
		record := make([]string, len(cols))
		for i, value := range raw {
			if value == nil {
				record[i] = "<NULL>"
			} else {
				record[i] = fmt.Sprint(value)
			}
		}
		out = append(out, record)
	}
	testutil.FailErr(t, "iterate "+table, rows.Err())
	return out
}

// Table-rebuild migration parts must refuse a stored table whose DDL differs
// from the expected shape and leave the database (table DDL, rows, indexes,
// triggers, and views) unchanged.
func TestTableRebuildPartsRefuseUnexpectedDDLUnchanged(t *testing.T) {
	cases := []struct {
		name      string
		part      Part
		table     string
		createSQL string
		seedSQL   string
		indexSQL  string
		trigger   string
		viewSQL   string
	}{
		{
			name:  "invocation_receipt_start_state/unexpected_invoked",
			part:  InvocationReceiptStartState(),
			table: "invocation_receipts",
			createSQL: `CREATE TABLE invocation_receipts (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL,
    recovery_policy TEXT NOT NULL DEFAULT 'none',
    failure_retryable INTEGER NOT NULL DEFAULT 0,
    invoked INTEGER NOT NULL DEFAULT 0,
    settled_at TEXT,
    created_at TEXT NOT NULL
)`,
			seedSQL:  `INSERT INTO invocation_receipts (id, status, recovery_policy, failure_retryable, invoked, settled_at, created_at) VALUES ('r1', 'running', 'none', 0, 0, NULL, '2026-01-01T00:00:00Z')`,
			indexSQL: `CREATE INDEX idx_invocation_receipts_status ON invocation_receipts(status)`,
			trigger:  `CREATE TRIGGER trg_invocation_receipts_audit AFTER INSERT ON invocation_receipts BEGIN INSERT INTO rebuild_audit(note) VALUES (NEW.id); END`,
			viewSQL:  `CREATE VIEW v_invocation_receipts AS SELECT id, status, invoked FROM invocation_receipts`,
		},
		{
			name:  "invocation_receipt_start_state/unexpected_settled_at",
			part:  InvocationReceiptStartState(),
			table: "invocation_receipts",
			createSQL: `CREATE TABLE invocation_receipts (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL,
    recovery_policy TEXT NOT NULL DEFAULT 'none',
    failure_retryable INTEGER NOT NULL DEFAULT 0,
    invoked INTEGER NOT NULL DEFAULT 0 CHECK (invoked IN (0,1)),
    settled_at TEXT DEFAULT NULL,
    created_at TEXT NOT NULL
)`,
			seedSQL:  `INSERT INTO invocation_receipts (id, status, recovery_policy, failure_retryable, invoked, settled_at, created_at) VALUES ('r1', 'running', 'none', 0, 0, NULL, '2026-01-01T00:00:00Z')`,
			indexSQL: `CREATE INDEX idx_invocation_receipts_status ON invocation_receipts(status)`,
			trigger:  `CREATE TRIGGER trg_invocation_receipts_audit AFTER INSERT ON invocation_receipts BEGIN INSERT INTO rebuild_audit(note) VALUES (NEW.id); END`,
			viewSQL:  `CREATE VIEW v_invocation_receipts AS SELECT id, status, invoked FROM invocation_receipts`,
		},
		{
			name:  "declared_vocabulary_lists/unexpected_status",
			part:  DeclaredVocabularyLists(),
			table: "checkpoints",
			createSQL: `CREATE TABLE checkpoints (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL DEFAULT 'pending',
    authority_format TEXT NOT NULL DEFAULT '',
    authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body))),
    result_json TEXT NOT NULL DEFAULT ''
)`,
			seedSQL:  `INSERT INTO checkpoints (id, status, authority_format, authority_body, result_json) VALUES ('c1', 'approved', '', '', '')`,
			indexSQL: `CREATE INDEX idx_checkpoints_status ON checkpoints(status)`,
			trigger:  `CREATE TRIGGER trg_checkpoints_audit AFTER INSERT ON checkpoints BEGIN INSERT INTO rebuild_audit(note) VALUES (NEW.id); END`,
			viewSQL:  `CREATE VIEW v_checkpoints AS SELECT id, status FROM checkpoints`,
		},
		{
			name:  "declared_vocabulary_lists/unexpected_authority_body",
			part:  DeclaredVocabularyLists(),
			table: "checkpoints",
			createSQL: `CREATE TABLE checkpoints (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'approved', 'rejected', 'edited', 'expired', 'challenged', 'canceled')),
    authority_format TEXT NOT NULL DEFAULT '',
    authority_body TEXT NOT NULL DEFAULT '',
    result_json TEXT NOT NULL DEFAULT ''
)`,
			seedSQL:  `INSERT INTO checkpoints (id, status, authority_format, authority_body, result_json) VALUES ('c1', 'approved', '', '', '')`,
			indexSQL: `CREATE INDEX idx_checkpoints_status ON checkpoints(status)`,
			trigger:  `CREATE TRIGGER trg_checkpoints_audit AFTER INSERT ON checkpoints BEGIN INSERT INTO rebuild_audit(note) VALUES (NEW.id); END`,
			viewSQL:  `CREATE VIEW v_checkpoints AS SELECT id, status FROM checkpoints`,
		},
		{
			name:  "outside_namespace/unexpected_kind",
			part:  OutsideNamespace(),
			table: "project_roots",
			createSQL: `CREATE TABLE project_roots (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL,
    path TEXT NOT NULL,
    label TEXT NOT NULL,
    is_primary INTEGER NOT NULL DEFAULT 0,
    added_at TEXT NOT NULL,
    kind TEXT NOT NULL DEFAULT 'attached'
)`,
			seedSQL:  `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind) VALUES ('pr1', 'p1', '/repo', 'repo', 1, '2026-01-01T00:00:00Z', 'attached')`,
			indexSQL: `CREATE INDEX idx_project_roots_project ON project_roots(project_id)`,
			trigger:  `CREATE TRIGGER trg_project_roots_audit AFTER INSERT ON project_roots BEGIN INSERT INTO rebuild_audit(note) VALUES (NEW.id); END`,
			viewSQL:  `CREATE VIEW v_project_roots AS SELECT id, kind FROM project_roots`,
		},
		{
			name:  "scan_finding_ledger_view/unexpected_left_coverage",
			part:  ScanFindingLedgerView(),
			table: "scan_finding_ledger",
			createSQL: `CREATE TABLE scan_finding_ledger (
    id TEXT PRIMARY KEY,
    left_coverage TEXT DEFAULT ''
)`,
			seedSQL:  `INSERT INTO scan_finding_ledger (id, left_coverage) VALUES ('f1', 'complete')`,
			indexSQL: `CREATE INDEX idx_scan_finding_ledger_cov ON scan_finding_ledger(left_coverage)`,
			trigger:  `CREATE TRIGGER trg_scan_finding_ledger_audit AFTER INSERT ON scan_finding_ledger BEGIN INSERT INTO rebuild_audit(note) VALUES (NEW.id); END`,
			viewSQL:  `CREATE VIEW v_scan_finding_ledger AS SELECT id, left_coverage FROM scan_finding_ledger`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("sqlite", ":memory:")
			testutil.FailErr(t, "open sqlite", err)
			t.Cleanup(func() { _ = db.Close() })
			db.SetMaxOpenConns(1)

			for _, stmt := range []string{
				`CREATE TABLE rebuild_audit (note TEXT NOT NULL)`,
				tc.createSQL,
				tc.indexSQL,
				tc.trigger,
				tc.viewSQL,
				tc.seedSQL,
			} {
				_, err := db.Exec(stmt)
				testutil.FailErr(t, "setup fixture", err)
			}

			beforeSchema := snapshotSchemaObjects(t, db)
			beforeRows := snapshotTableRows(t, db, tc.table)

			tx, err := db.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin tx", err)
			err = tc.part.Apply(t.Context(), tx)
			if err == nil {
				_ = tx.Rollback()
				t.Fatalf("Apply(%s) succeeded on unexpected DDL, want refusal", tc.name)
			}
			if !strings.Contains(err.Error(), "definition differs from its expected shape") {
				_ = tx.Rollback()
				t.Fatalf("Apply(%s) error = %v, want unexpected-shape refusal", tc.name, err)
			}
			testutil.FailErr(t, "rollback refused migration", tx.Rollback())

			afterSchema := snapshotSchemaObjects(t, db)
			afterRows := snapshotTableRows(t, db, tc.table)
			if !reflect.DeepEqual(beforeSchema, afterSchema) {
				t.Fatalf("schema objects changed after refused migration:\nbefore: %#v\nafter:  %#v", beforeSchema, afterSchema)
			}
			if !reflect.DeepEqual(beforeRows, afterRows) {
				t.Fatalf("table rows changed after refused migration:\nbefore: %#v\nafter:  %#v", beforeRows, afterRows)
			}
		})
	}
}

func TestInvocationReceiptStartStateApplyAndWrites(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "receipts.db")
	db, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open sqlite", err)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	for _, stmt := range []string{
		`CREATE TABLE rebuild_audit (note TEXT NOT NULL)`,
		`CREATE TABLE invocation_receipts (
    id TEXT PRIMARY KEY,
    status TEXT NOT NULL,
    recovery_policy TEXT NOT NULL DEFAULT 'none',
    failure_code TEXT,
    failure_retryable INTEGER NOT NULL DEFAULT 0,
    invoked INTEGER NOT NULL DEFAULT 0 CHECK (invoked IN (0,1)),
    created_at TEXT NOT NULL,
    settled_at TEXT,
    CHECK (id != '')
)`,
		`CREATE INDEX idx_invocation_receipts_status ON invocation_receipts(status)`,
		`CREATE TRIGGER trg_invocation_receipts_audit AFTER INSERT ON invocation_receipts BEGIN INSERT INTO rebuild_audit(note) VALUES (NEW.id); END`,
		`CREATE VIEW v_invocation_receipts AS SELECT id, status, invoked FROM invocation_receipts`,
		`CREATE TABLE messages (id TEXT PRIMARY KEY, tool_result_json TEXT)`,
		`CREATE TABLE compaction_views (session_id TEXT PRIMARY KEY, view_json TEXT NOT NULL)`,
		`INSERT INTO invocation_receipts (id, status, recovery_policy, failure_code, failure_retryable, invoked, settled_at, created_at) VALUES
			('running_read', 'running', 'none', NULL, 0, 0, NULL, '2026-01-01T00:00:00Z'),
			('interrupted_read', 'interrupted', 'none', 'TOOL_OWNER_INTERRUPTED', 0, 0, '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z'),
			('interrupted_write', 'interrupted', 'explicit', 'TOOL_OWNER_INTERRUPTED', 1, 0, '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z'),
			('ran_int_write', 'interrupted', 'abandon', 'TOOL_OWNER_INTERRUPTED', 1, 1, '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z'),
			('ran_int_read', 'interrupted', 'none', 'TOOL_OWNER_INTERRUPTED', 1, 1, '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z'),
			('err_int_write', 'error', 'abandon', 'TOOL_OWNER_INTERRUPTED', 1, 1, '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z'),
			('completed_call', 'completed', 'none', NULL, 0, 1, '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z'),
			('rejected_call', 'rejected', 'abandon', 'DENIED', 1, 0, '2026-01-01T00:00:01Z', '2026-01-01T00:00:00Z')`,
		`INSERT INTO messages (id, tool_result_json) VALUES
			('m_int_read', '{"content":"stopped","tool":"read","invocation":{"id":"interrupted_read","status":"interrupted","invoked":false,"recovery_policy":"none","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":false}}}'),
			('m_int_write', '{"content":"stopped","tool":"write","tool_args":{"path":"a.txt"},"invocation":{"id":"interrupted_write","status":"interrupted","invoked":false,"recovery_policy":"explicit","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_ran_int_write', '{"content":"stopped","tool":"write","invocation":{"id":"ran_int_write","status":"interrupted","invoked":true,"recovery_policy":"abandon","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_ran_int_read', '{"content":"stopped","tool":"read","invocation":{"id":"ran_int_read","status":"interrupted","invoked":true,"recovery_policy":"none","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_err_int_write', '{"content":"stopped","tool":"write","invocation":{"id":"err_int_write","status":"error","invoked":true,"recovery_policy":"abandon","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_orphan_int', '{"content":"orphan","tool":"write","invocation":{"id":"deleted_receipt","status":"interrupted","invoked":false,"recovery_policy":"abandon","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_orphan_ran_write', '{"content":"orphan-ran-w","tool":"write","invocation":{"id":"deleted_ran_w","status":"interrupted","invoked":true,"recovery_policy":"abandon","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_orphan_ran_read', '{"content":"orphan-ran-r","tool":"read","invocation":{"id":"deleted_ran_r","status":"interrupted","invoked":true,"recovery_policy":"none","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_orphan_err_int', '{"content":"orphan-err","tool":"write","invocation":{"id":"deleted_err","status":"error","invoked":true,"recovery_policy":"abandon","failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true}}}'),
			('m_orphan_rejected', '{"content":"orphan-rej","tool":"write","invocation":{"id":"deleted_rej","status":"rejected","invoked":false,"recovery_policy":"abandon","failure":{"code":"DENIED","class":"host_rejection","retryable":true}}}'),
			('m_rejected', '{"content":"denied","tool":"write","invocation":{"id":"rejected_call","status":"rejected","invoked":false,"recovery_policy":"abandon","failure":{"code":"DENIED","class":"host_rejection","retryable":true}}}'),
			('m_completed', '{"content":"ok","tool":"read","invocation":{"id":"completed_call","status":"completed","invoked":true,"recovery_policy":"none"}}')`,
		`INSERT INTO compaction_views (session_id, view_json) VALUES
			('sess_stale', '{"format":1,"messages":[{"tool_result":{"invocation":{"status":"interrupted","invoked":false}}}]}'),
			('sess_stale_err', '{"format":1,"messages":[{"tool_result":{"invocation":{"status":"error","invoked":true,"failure":{"code":"TOOL_OWNER_INTERRUPTED"}}}}]}'),
			('sess_clean', '{"format":1,"messages":[{"tool_result":{"invocation":{"status":"completed","invoked":true}}}]}')`,
	} {
		_, err := db.Exec(stmt)
		testutil.FailErr(t, "setup invocation_receipts fixture", err)
	}

	part := InvocationReceiptStartState()
	estimate, err := part.Writes(t.Context(), db, 0)
	testutil.FailErr(t, "estimate writes", err)
	if estimate == 0 {
		t.Fatal("Writes returned 0, want positive estimate")
	}

	tx, err := db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin tx", err)
	testutil.FailErr(t, "apply invocation receipt start state", part.Apply(t.Context(), tx))
	testutil.FailErr(t, "commit tx", tx.Commit())

	type wantRow struct {
		ownerStarted     int
		invokedValid     bool
		invokedValue     int64
		failureRetryable int
	}
	want := map[string]wantRow{
		"running_read":      {ownerStarted: 1, invokedValid: false, failureRetryable: 0},
		"interrupted_read":  {ownerStarted: 1, invokedValid: false, failureRetryable: 1},
		"interrupted_write": {ownerStarted: 1, invokedValid: false, failureRetryable: 0},
		"ran_int_write":     {ownerStarted: 1, invokedValid: true, invokedValue: 1, failureRetryable: 0},
		"ran_int_read":      {ownerStarted: 1, invokedValid: true, invokedValue: 1, failureRetryable: 1},
		"err_int_write":     {ownerStarted: 1, invokedValid: true, invokedValue: 1, failureRetryable: 0},
		"completed_call":    {ownerStarted: 1, invokedValid: true, invokedValue: 1, failureRetryable: 0},
		"rejected_call":     {ownerStarted: 0, invokedValid: true, invokedValue: 0, failureRetryable: 1},
	}
	for id, w := range want {
		var ownerStarted, failureRetryable int
		var invoked sql.NullInt64
		testutil.FailErr(t, "read "+id, db.QueryRow(
			`SELECT owner_started, invoked, failure_retryable FROM invocation_receipts WHERE id = ?`, id,
		).Scan(&ownerStarted, &invoked, &failureRetryable))
		if ownerStarted != w.ownerStarted || invoked.Valid != w.invokedValid || (w.invokedValid && invoked.Int64 != w.invokedValue) || failureRetryable != w.failureRetryable {
			t.Errorf("%s = (owner_started=%d, invoked=%v, retryable=%d), want (owner_started=%d, invokedValid=%v/%d, retryable=%d)",
				id, ownerStarted, invoked, failureRetryable, w.ownerStarted, w.invokedValid, w.invokedValue, w.failureRetryable)
		}
	}

	// Verify restored index, trigger, and view all exist after rebuild.
	var count int
	testutil.FailErr(t, "count restored schema objects", db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('idx_invocation_receipts_status', 'trg_invocation_receipts_audit', 'v_invocation_receipts')`,
	).Scan(&count))
	if count != 3 {
		t.Fatalf("restored schema object count = %d, want 3", count)
	}

	// Verify messages.tool_result_json copies match ledger and orphan rules
	// without touching unrelated fields.
	type wantMsg struct {
		invokedType   sql.NullString
		ownerStarted  sql.NullString
		retryableType sql.NullString
		content       string
	}
	wantMsgs := map[string]wantMsg{
		"m_int_read":         {invokedType: sql.NullString{}, ownerStarted: sql.NullString{String: "true", Valid: true}, retryableType: sql.NullString{String: "true", Valid: true}, content: "stopped"},
		"m_int_write":        {invokedType: sql.NullString{}, ownerStarted: sql.NullString{String: "true", Valid: true}, retryableType: sql.NullString{String: "false", Valid: true}, content: "stopped"},
		"m_ran_int_write":    {invokedType: sql.NullString{String: "true", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "false", Valid: true}, content: "stopped"},
		"m_ran_int_read":     {invokedType: sql.NullString{String: "true", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "true", Valid: true}, content: "stopped"},
		"m_err_int_write":    {invokedType: sql.NullString{String: "true", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "false", Valid: true}, content: "stopped"},
		"m_orphan_int":       {invokedType: sql.NullString{}, ownerStarted: sql.NullString{String: "true", Valid: true}, retryableType: sql.NullString{String: "false", Valid: true}, content: "orphan"},
		"m_orphan_ran_write": {invokedType: sql.NullString{String: "true", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "false", Valid: true}, content: "orphan-ran-w"},
		"m_orphan_ran_read":  {invokedType: sql.NullString{String: "true", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "true", Valid: true}, content: "orphan-ran-r"},
		"m_orphan_err_int":   {invokedType: sql.NullString{String: "true", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "false", Valid: true}, content: "orphan-err"},
		"m_orphan_rejected":  {invokedType: sql.NullString{String: "false", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "true", Valid: true}, content: "orphan-rej"},
		"m_rejected":         {invokedType: sql.NullString{String: "false", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{String: "true", Valid: true}, content: "denied"},
		"m_completed":        {invokedType: sql.NullString{String: "true", Valid: true}, ownerStarted: sql.NullString{}, retryableType: sql.NullString{}, content: "ok"},
	}
	for id, w := range wantMsgs {
		var invokedType, ownerStarted, retryableType sql.NullString
		var content string
		testutil.FailErr(t, "read message "+id, db.QueryRow(
			`SELECT json_type(tool_result_json, '$.invocation.invoked'),
			        json_type(tool_result_json, '$.invocation.owner_started'),
			        json_type(tool_result_json, '$.invocation.failure.retryable'),
			        json_extract(tool_result_json, '$.content')
			 FROM messages WHERE id = ?`, id,
		).Scan(&invokedType, &ownerStarted, &retryableType, &content))
		if invokedType != w.invokedType || ownerStarted != w.ownerStarted || retryableType != w.retryableType || content != w.content {
			t.Errorf("message %s = (invoked=%+v, owner_started=%+v, retryable=%+v, content=%q), want (%+v, %+v, %+v, %q)",
				id, invokedType, ownerStarted, retryableType, content, w.invokedType, w.ownerStarted, w.retryableType, w.content)
		}
	}
	var keptPath string
	testutil.FailErr(t, "read untouched tool_args.path", db.QueryRow(
		`SELECT json_extract(tool_result_json, '$.tool_args.path') FROM messages WHERE id = 'm_int_write'`,
	).Scan(&keptPath))
	if keptPath != "a.txt" {
		t.Fatalf("m_int_write tool_args.path = %q, want a.txt", keptPath)
	}

	// Stale compaction view with interrupted receipts is invalidated; clean view stays.
	var remainingViews int
	var remainingSession string
	testutil.FailErr(t, "count remaining compaction views", db.QueryRow(`SELECT COUNT(*), COALESCE(MIN(session_id), '') FROM compaction_views`).Scan(&remainingViews, &remainingSession))
	if remainingViews != 1 || remainingSession != "sess_clean" {
		t.Fatalf("compaction_views after apply = (%d, %q), want (1, sess_clean)", remainingViews, remainingSession)
	}
}
