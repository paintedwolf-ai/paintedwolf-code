package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type releasedDraft struct {
	id         string
	wantStatus api.DraftStatus
	searchHits int
}

func TestDraftUpgradePreservesIndexedRowsAndLeavesUnprovenCommittedRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drafts.db")
	source := releasedRevision4Store(t, path)
	tx, err := source.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin released draft fixture", err)
	var drafts []releasedDraft
	for _, role := range api.AllMessageRoleValues() {
		for _, kind := range []api.MessageKind{"", api.MessageKindDraft} {
			for _, status := range append(api.AllDraftStatusValues(), "") {
				if status == api.DraftStatusStep {
					continue // This status is the migration's destination.
				}
				for _, visibility := range api.AllMessageVisibilityValues() {
					for _, calls := range []string{"", "[]", `[{"id":"call","name":"read","args":{}}]`} {
						row := api.Message{Role: role, Kind: kind, DraftStatus: status, Visibility: visibility}
						drafts = append(drafts, seedReleasedDraft(t, tx, len(drafts)+1, row, calls))
					}
				}
			}
		}
	}
	testutil.FailErr(t, "commit released draft fixture", tx.Commit())
	testutil.FailErr(t, "close released draft store", source.Close())
	testutil.FailErr(t, "upgrade drafts", UpgradeStaged(t.Context(), path))
	store, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded drafts", err)
	defer func() { testutil.FailErr(t, "close upgraded drafts", store.Close()) }()
	for _, row := range drafts {
		var status api.DraftStatus
		testutil.FailErr(t, "read migrated draft status", store.QueryRowContext(t.Context(),
			"SELECT draft_status FROM messages WHERE id=?", row.id).Scan(&status))
		if status != row.wantStatus || draftSearchHits(t, store, row.id) != row.searchHits {
			t.Fatalf("%s: status=%q, want %q with %d search hits", row.id, status, row.wantStatus, row.searchHits)
		}
	}
}

func TestDraftStepVisibilityRewritesOnlyProvenReleasedToolSteps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mixed-drafts.db")
	source := releasedRevision4Store(t, path)
	tx, err := source.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin mixed draft fixture", err)

	insertMsg := func(sessionID, id string, ord int, role, origin, kind, visibility, draftStatus string, dvc int, calls, toolResult, completionReport string) int {
		t.Helper()
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO session_entries(id, session_id, ord, resource_kind, resource_id, created_at)
			VALUES (?, ?, ?, 'utterance', ?, '2026-01-01T00:00:00Z')`, id, sessionID, ord, id)
		testutil.FailErr(t, "insert slot "+id, err)
		var callsVal, toolResultVal, cr any
		if calls != "" {
			callsVal = calls
		}
		if toolResult != "" {
			toolResultVal = toolResult
		}
		if completionReport != "" {
			cr = completionReport
		}
		_, err = tx.ExecContext(t.Context(), `
			INSERT INTO messages(id, entry_id, session_id, ord, role, content, origin, authority, trust_tier, kind, visibility, draft_version_count, draft_status, tool_calls_json, tool_result_json, completion_report_json, ts)
			VALUES (?, ?, ?, ?, ?, ?, ?, 'none', 'trusted', ?, ?, ?, ?, ?, ?, ?, '2026-01-01T00:00:00Z')`,
			id, id, sessionID, ord, role, id, origin, kind, visibility, dvc, draftStatus, callsVal, toolResultVal, cr)
		testutil.FailErr(t, "insert message "+id, err)
		return draftSearchHits(t, tx, id)
	}
	insertReceipt := func(sessionID, id, msgID, callID string) {
		t.Helper()
		_, err := tx.ExecContext(t.Context(), `
			INSERT INTO invocation_receipts(id, project_id, session_id, assistant_message_id, tool_call_id, tool_name, contract_digest, args_digest, owner, lifecycle, reversibility, evidence_policy, recovery_policy, status, invoked, started_at)
			SELECT ?, project_id, ?, ?, ?, 'read', 'digest', 'args', 'filesystem', 'read_only', 'reversible', 'result', 'none', 'completed', 1, '2026-01-01T00:00:00Z'
			FROM sessions WHERE id = ?`,
			id, sessionID, msgID, callID, sessionID)
		testutil.FailErr(t, "insert receipt "+id, err)
	}

	const sess = "fixture-session"
	const otherSess = "other-session"
	_, err = tx.ExecContext(t.Context(), `
		INSERT INTO sessions(id, project_id, owner_person_id, posture, title, created_at, activity_at, updated_at)
		SELECT ?, project_id, owner_person_id, posture, 'Other', created_at, activity_at, updated_at
		FROM sessions WHERE id = ?`, otherSess, sess)
	testutil.FailErr(t, "insert other session", err)

	var cases []releasedDraft
	record := func(id string, want api.DraftStatus, hits int) {
		cases = append(cases, releasedDraft{id: id, wantStatus: want, searchHits: hits})
	}

	// 1. Proven first-attempt tool step backed by invocation_receipts.
	hits := insertMsg(sess, "stepreceipt1", 1, "assistant", "model", "", "transcript", "committed", 1,
		`[{"id":"call_r1","name":"read","args":{}}]`, "", "")
	insertReceipt(sess, "rcpt1", "stepreceipt1", "call_r1")
	record("stepreceipt1", api.DraftStatusStep, hits)

	// 2. Proven retried tool step (kind=draft, dvc=2) backed by matching tool_result tool_call_id.
	hits = insertMsg(sess, "stepretried2", 2, "assistant", "model", "draft", "transcript", "committed", 2,
		`[{"id":"call_t2","name":"read","args":{}}]`, "", "")
	insertMsg(sess, "toolres2", 3, "tool", "host", "", "transcript", "", 0,
		"", `{"tool":"read","tool_call_id":"call_t2"}`, "")
	record("stepretried2", api.DraftStatusStep, hits)

	// 3. Proven tool step backed by tool_result assistant_message_id.
	hits = insertMsg(sess, "stepamsg3", 4, "assistant", "model", "", "transcript", "committed", 1,
		`[{"id":"call_t3","name":"ask_user","args":{}}]`, "", "")
	insertMsg(sess, "toolres3", 5, "tool", "host", "", "transcript", "", 0,
		"", `{"tool":"ask_user","assistant_message_id":"stepamsg3"}`, "")
	record("stepamsg3", api.DraftStatusStep, hits)

	// 4. Unproven committed assistant row with non-empty tool_calls_json but no receipt/tool-result.
	hits = insertMsg(sess, "unproven4", 6, "assistant", "model", "draft", "transcript", "committed", 1,
		`[{"id":"call_orphan","name":"read","args":{}}]`, "", "")
	record("unproven4", api.DraftStatusCommitted, hits)

	// 5. Committed completion_report must stay committed even if tool_calls_json and a receipt exist.
	hits = insertMsg(sess, "report5", 7, "assistant", "model", "completion_report", "transcript", "committed", 1,
		`[{"id":"call_rep","name":"read","args":{}}]`, "", "")
	insertReceipt(sess, "rcpt5", "report5", "call_rep")
	record("report5", api.DraftStatusCommitted, hits)

	// 6. Committed row with completion_report_json must stay committed.
	hits = insertMsg(sess, "reportjson6", 8, "assistant", "model", "", "transcript", "committed", 1,
		`[{"id":"call_rj","name":"read","args":{}}]`, "", `{"scope":"phase"}`)
	insertReceipt(sess, "rcpt6", "reportjson6", "call_rj")
	record("reportjson6", api.DraftStatusCommitted, hits)

	// 7. Non-model origin must stay committed.
	hits = insertMsg(sess, "hostorigin7", 9, "assistant", "host", "", "transcript", "committed", 1,
		`[{"id":"call_ho","name":"read","args":{}}]`, "", "")
	insertReceipt(sess, "rcpt7", "hostorigin7", "call_ho")
	record("hostorigin7", api.DraftStatusCommitted, hits)

	// 8. Internal visibility must stay committed.
	hits = insertMsg(sess, "internal8", 10, "assistant", "model", "", "internal", "committed", 1,
		`[{"id":"call_in","name":"read","args":{}}]`, "", "")
	insertReceipt(sess, "rcpt8", "internal8", "call_in")
	record("internal8", api.DraftStatusCommitted, hits)

	// 9. Zero draft_version_count (not written by provisional_turn commit) must stay committed.
	hits = insertMsg(sess, "zerodvc9", 11, "assistant", "model", "", "transcript", "committed", 0,
		`[{"id":"call_zd","name":"read","args":{}}]`, "", "")
	insertReceipt(sess, "rcpt9", "zerodvc9", "call_zd")
	record("zerodvc9", api.DraftStatusCommitted, hits)

	// 10. Tool result in a different session or earlier ord does not prove a step.
	insertMsg(sess, "earlytool10", 12, "tool", "host", "", "transcript", "", 0,
		"", `{"tool":"read","tool_call_id":"call_early"}`, "")
	hits = insertMsg(sess, "wrongord10", 13, "assistant", "model", "", "transcript", "committed", 1,
		`[{"id":"call_early","name":"read","args":{}}]`, "", "")
	record("wrongord10", api.DraftStatusCommitted, hits)

	hits = insertMsg(sess, "wrongsess11", 14, "assistant", "model", "", "transcript", "committed", 1,
		`[{"id":"call_cross","name":"read","args":{}}]`, "", "")
	insertMsg(otherSess, "crosstool11", 15, "tool", "host", "", "transcript", "", 0,
		"", `{"tool":"read","tool_call_id":"call_cross","assistant_message_id":"wrongsess11"}`, "")
	record("wrongsess11", api.DraftStatusCommitted, hits)

	// 11. Ordinary committed prose draft stays committed.
	hits = insertMsg(sess, "prose12", 16, "assistant", "model", "draft", "transcript", "committed", 1,
		"[]", "", "")
	record("prose12", api.DraftStatusCommitted, hits)

	testutil.FailErr(t, "commit mixed draft fixture", tx.Commit())
	testutil.FailErr(t, "close mixed draft store", source.Close())
	testutil.FailErr(t, "upgrade mixed drafts", UpgradeStaged(t.Context(), path))

	store, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded mixed drafts", err)
	defer func() { testutil.FailErr(t, "close upgraded mixed drafts", store.Close()) }()
	for _, tc := range cases {
		var status api.DraftStatus
		testutil.FailErr(t, "read migrated status "+tc.id, store.QueryRowContext(t.Context(),
			"SELECT draft_status FROM messages WHERE id=?", tc.id).Scan(&status))
		if status != tc.wantStatus || draftSearchHits(t, store, tc.id) != tc.searchHits {
			t.Fatalf("%s: status=%q (want %q), searchHits=%d (want %d)",
				tc.id, status, tc.wantStatus, draftSearchHits(t, store, tc.id), tc.searchHits)
		}
	}
}

func seedReleasedDraft(t *testing.T, tx *sql.Tx, ord int, row api.Message, calls string) releasedDraft {
	t.Helper()
	id := fmt.Sprintf("draftprobe%d", ord)
	_, err := tx.ExecContext(t.Context(), `
		INSERT INTO session_entries(id, session_id, ord, resource_kind, resource_id, created_at)
		VALUES (?, 'fixture-session', ?, 'utterance', ?, '2026-01-01T00:00:00Z')`, id, ord, id)
	testutil.FailErr(t, "insert released slot", err)
	_, err = tx.ExecContext(t.Context(), `
		INSERT INTO messages(id, entry_id, session_id, ord, role, content, origin, authority, trust_tier, kind, draft_version_count, draft_status, tool_calls_json, visibility, ts)
		VALUES (?, ?, 'fixture-session', ?, ?, ?, 'model', 'none', 'trusted', ?, 1, ?, ?, ?, '2026-01-01T00:00:00Z')`,
		id, id, ord, row.Role, id, row.Kind, row.DraftStatus, calls, row.Visibility)
	testutil.FailErr(t, "insert released draft", err)
	// Without durable execution evidence (invocation_receipts or a matching tool result),
	// every row keeps its original draft_status.
	return releasedDraft{id: id, wantStatus: row.DraftStatus, searchHits: draftSearchHits(t, tx, id)}
}

func draftSearchHits(t *testing.T, store DBTX, term string) int {
	t.Helper()
	var count int
	testutil.FailErr(t, "search draft", store.QueryRowContext(t.Context(),
		"SELECT count(*) FROM messages_fts WHERE messages_fts MATCH ?", term).Scan(&count))
	return count
}
