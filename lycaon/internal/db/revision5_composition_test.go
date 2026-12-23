package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The released writer stored an XML envelope in three places. Ordinary messages
// can quote the same fields without being worker results.
const (
	mixedEnvelope = `<task state="complete"><summary>completed</summary><proof_json>{&#34;changed_paths&#34;:[&#34;src/a.go&#34;]}</proof_json></task>`
	mixedExample  = `Quoted example <proof_json>{"changed_paths":["sample.go"]}</proof_json>`
)

// Rejecting the last transformation must also undo the earlier transcript,
// worker and search changes. Only the coverage input differs between the stores.
func TestRevision5ComposesRetainedHistoryAtomically(t *testing.T) {
	for _, tc := range []struct {
		name     string
		coverage string
		refuse   bool
	}{
		{"released", "bounded", false},
		{"undeclared coverage", "unrecognized", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.db")
			seedRevision5History(t, path, tc.coverage)
			var original os.FileInfo
			var before string
			var names []string
			if tc.refuse {
				var err error
				original, err = os.Stat(path)
				testutil.FailErr(t, "stat released store", err)
				before = sealedHistoryDigest(t, path)
				names = durableSiblings(t, filepath.Dir(path))
			}
			err := UpgradeStaged(t.Context(), path)
			if tc.refuse {
				if err == nil {
					t.Fatal("accepted an unrecognized coverage value")
				}
				checkRefusedHistory(t, path, original, tc.coverage)
				if fileDigest(t, path) != before {
					t.Errorf("refusal changed the released store beyond journal sealing: %v", err)
				}
				if got := durableSiblings(t, filepath.Dir(path)); !slices.Equal(got, names) {
					t.Errorf("refusal left files %v, had %v", got, names)
				}
				return
			}
			testutil.FailErr(t, "upgrade retained history", err)
			testutil.FailErr(t, "reopen retained history", UpgradeStaged(t.Context(), path))
			checkRevision5History(t, path)
		})
	}
}

func checkRefusedHistory(t *testing.T, path string, original os.FileInfo, coverage string) {
	t.Helper()
	current, err := os.Stat(path)
	testutil.FailErr(t, "stat refused store", err)
	if !os.SameFile(current, original) {
		t.Fatal("refused upgrade replaced the source file")
	}
	store, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open refused store", err)
	defer func() { testutil.FailErr(t, "close refused store", store.Close()) }()
	got, err := inspectSchema(t.Context(), store)
	testutil.FailErr(t, "inspect refused store", err)
	if got != releasedBaseline(t, 4) {
		t.Errorf("refused upgrade changed released schema to %+v", got)
	}
	var status api.DraftStatus
	var changed, left string
	testutil.FailErr(t, "read refused history", store.QueryRowContext(t.Context(), `SELECT
		(SELECT draft_status FROM messages WHERE id='step'),
		(SELECT json_extract(result_json,'$.change_report.changed_paths[0]') FROM worker_jobs WHERE id='worker1'),
		(SELECT left_coverage FROM scan_finding_ledger WHERE fingerprint='finding')`).Scan(&status, &changed, &left))
	if status != api.DraftStatusCommitted || changed != "src/a.go" || left != coverage {
		t.Errorf("refused history has status %q, path %q and coverage %q", status, changed, left)
	}
}

// A retained upgrade seals the source before copying. Compare with a separately
// sealed copy so WAL housekeeping cannot hide a change to the original.
func sealedHistoryDigest(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read released source", err)
	control := filepath.Join(t.TempDir(), "control.db")
	testutil.FailErr(t, "copy released source", os.WriteFile(control, raw, 0o600))
	testutil.FailErr(t, "seal comparison copy", sealRebuiltStore(t.Context(), control))
	return fileDigest(t, control)
}

func seedRevision5History(t *testing.T, path, coverage string) {
	t.Helper()
	source := releasedRevision4Store(t, path)
	defer func() { testutil.FailErr(t, "close released history", source.Close()) }()
	tx, err := source.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin released history", err)
	defer func() { _ = tx.Rollback() }()
	exec := func(label, query string, args ...any) {
		t.Helper()
		_, err := tx.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, label, err)
	}
	exec("insert worker", `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at, completed_at, result_json)
		VALUES ('worker1','fixture-project','fixture-session','implementer','complete','task','brief',
		        '2026-01-01T00:00:00Z','2026-01-01T00:01:00Z',
		        '{"status":"complete","change_report":{"changed_paths":["src/a.go"],"receipt_count":9007199254740993}}')`)
	exec("insert transcript slots", `INSERT INTO session_entries(id, session_id, ord, resource_kind, resource_id, created_at)
		SELECT id, 'fixture-session', ord, 'utterance', id, '2026-01-01T00:00:00Z'
		FROM (SELECT 'example' AS id, 1 AS ord UNION ALL SELECT 'step', 2
		      UNION ALL SELECT 'result', 3 UNION ALL SELECT 'prose', 4)`)
	exec("insert transcript", `INSERT INTO messages
		(id, entry_id, session_id, ord, role, origin, authority, trust_tier, content, kind, draft_status,
		 draft_version_count, tool_calls_json, tool_result_json, worker_summary_json, ts)
		VALUES
		('example','example','fixture-session',1,'user','user','user','trusted',?,'','',0,NULL,NULL,NULL,'2026-01-01T00:00:00Z'),
		('step','step','fixture-session',2,'assistant','model','none','trusted','stepsearch','draft','committed',2,
		 '[{"id":"call","name":"task","args":{}}]',NULL,NULL,'2026-01-01T00:00:01Z'),
		('result','result','fixture-session',3,'tool','tool','none','untrusted',?,'','',0,NULL,
		 json_object('tool','task','tool_call_id','call','assistant_message_id','step','content',?),
		 json_object('worker_id','worker1','status','complete','agent_type','implementer','envelope',?),'2026-01-01T00:01:00Z'),
		('prose','prose','fixture-session',4,'assistant','model','none','trusted','prosesearch','draft','committed',1,
		 NULL,NULL,NULL,'2026-01-01T00:01:01Z')`, mixedExample, mixedEnvelope, mixedEnvelope, mixedEnvelope)
	exec("insert scanner series", `INSERT INTO scan_series(canonical_path, scanner_id, categories_json, updated_at)
		VALUES ('/fixture','scanner','[]','2026-01-01T00:01:00Z')`)
	exec("insert finding", `INSERT INTO scan_finding_ledger
		(canonical_path, scanner_id, fingerprint, state, level_rank, first_seen_at, last_event_at, left_target_kind, left_coverage, finding_json)
		VALUES ('/fixture','scanner','finding','fixed',1,'2026-01-01T00:00:00Z','2026-01-01T00:01:00Z','full',?,'{}')`, coverage)
	testutil.FailErr(t, "commit released history", tx.Commit())
}

func checkRevision5History(t *testing.T, path string) {
	t.Helper()
	store, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open migrated history", err)
	defer func() { testutil.FailErr(t, "close migrated history", store.Close()) }()
	ctx := t.Context()
	var step, prose api.DraftStatus
	testutil.FailErr(t, "read drafts", store.QueryRowContext(ctx, `SELECT a.draft_status, b.draft_status
		FROM messages a, messages b WHERE a.id='step' AND b.id='prose'`).Scan(&step, &prose))
	if step != api.DraftStatusStep || prose != api.DraftStatusCommitted {
		t.Errorf("step and prose statuses = %q, %q", step, prose)
	}
	for _, term := range []string{"stepsearch", "prosesearch"} {
		if got := draftSearchHits(t, store, term); got != 1 {
			t.Errorf("search hits for %s = %d, want 1", term, got)
		}
	}
	var example, content, result, envelope string
	testutil.FailErr(t, "read transcript", store.QueryRowContext(ctx, `SELECT a.content, b.content,
		json_extract(b.tool_result_json,'$.content'), json_extract(b.worker_summary_json,'$.envelope')
		FROM messages a, messages b WHERE a.id='example' AND b.id='result'`).Scan(&example, &content, &result, &envelope))
	if example != mixedExample || content != mixedEnvelope || result != mixedEnvelope || envelope != mixedEnvelope {
		t.Errorf("migration rewrote historical content or diverged worker envelope copies")
	}
	var count, files int64
	testutil.FailErr(t, "read worker summary", store.QueryRowContext(ctx, `SELECT json_extract(result_json,'$.change_report.receipt_count'),
		json_extract(result_json,'$.change_report.changed.files') FROM worker_jobs WHERE id='worker1'`).Scan(&count, &files))
	if count != 9007199254740993 || files != 1 {
		t.Errorf("worker summary = %d receipts, %d files", count, files)
	}
	var state api.FindingLedgerState
	testutil.FailErr(t, "read ledger", store.QueryRowContext(ctx, `SELECT ledger_state FROM scan_finding_ledger_view
		WHERE canonical_path='/fixture' AND scanner_id='scanner' AND fingerprint='finding'`).Scan(&state))
	if state != api.FindingLedgerNotObserved {
		t.Errorf("bounded full scan gave %q, want not observed", state)
	}
}
