package questionledgers_test

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/questionrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// releasedStore opens a copy of the store that 1.0.2 left, with one of its sessions.
func releasedStore(t *testing.T) (path string, conn *sql.DB, projectID, sessionID string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path = filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	conn, err = sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	testutil.FailErr(t, "find a released session", conn.QueryRow(`SELECT project_id, id FROM sessions LIMIT 1`).Scan(&projectID, &sessionID))
	return path, conn, projectID, sessionID
}

// seedReleased runs statements of the released shape, each with its arguments.
func seedReleased(t *testing.T, conn *sql.DB, statements ...[]any) {
	t.Helper()
	for _, statement := range statements {
		query, _ := statement[0].(string)
		_, err := conn.Exec(query, statement[1:]...)
		testutil.FailErr(t, query, err)
	}
}

const (
	releasedChildSQL = `INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, title, created_at, updated_at, activity_at)
		SELECT ?, project_id, owner_person_id, posture, id, 'worker', '2026-10-01T00:00:00Z', '2026-10-01T00:00:00Z', '2026-10-01T00:00:00Z'
		FROM sessions WHERE id = ?`
	releasedJobSQL = `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, workspace_key, created_at, completed_at)
		VALUES (?, ?, ?, ?, 'implementer', ?, 'work', 'work', ?, '2026-10-01T00:00:01Z', '2026-10-01T00:05:00Z')`
	releasedDecisionSQL = `INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at) VALUES (?, ?, ?, '2026-10-01T00:00:02Z')`
)

// What ended before the upgrade reads as ended after it: a job keeps no question
// and no wait, and a scan has the event of its end, which writing it again
// does not repeat.
func TestWhatEndedBeforeTheUpgradeStaysEnded(t *testing.T) {
	ctx := t.Context()
	path, conn, projectID, parentID := releasedStore(t)
	for _, status := range api.WorkerStatusTerminalValues() {
		job, child := "job-"+string(status), "child-"+string(status)
		seedReleased(t, conn,
			[]any{releasedChildSQL, child, parentID},
			[]any{releasedJobSQL, job, projectID, parentID, child, status, "ws-" + job},
			[]any{releasedDecisionSQL, child, job, `{"worker_id":"` + job + `","question":"Which format?"}`},
			[]any{`INSERT INTO wait_leases (id, session_id, project_id, worker_job_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
				VALUES (?, ?, ?, ?, 'call', 'profile', 'armed', 0, '[]', '2026-10-01T00:00:03Z', '2026-10-01T00:00:03Z')`, "wait-" + job, child, projectID, job},
		)
	}
	outcomes := map[string]string{}
	for _, status := range api.AllCodeScanStatusValues() {
		mapped, err := questionledgers.MapScanStatus(status)
		testutil.FailErr(t, "map scan status "+string(status), err)
		if mapped.State != questionledgers.TaskDone {
			continue
		}
		id := "scan-" + string(status)
		outcomes[id] = string(mapped.Outcome)
		seedReleased(t, conn,
			[]any{`INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, completed_at, reuse_key)
				VALUES (?, '/tmp/scanned', '["security"]', ?, '2026-10-01T00:00:01Z', '2026-10-01T00:06:00Z', ?)`, id, status, id},
			[]any{`INSERT INTO session_scan_bindings (session_id, scan_id, created_at) VALUES (?, ?, '2026-10-01T00:00:01Z')`, parentID, id},
		)
	}
	testutil.FailErr(t, "close released store", conn.Close())
	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(ctx, path))
	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()

	var left int
	testutil.FailErr(t, "count what ended jobs left open", upgraded.QueryRow(`SELECT
		(SELECT count(*) FROM worker_decisions WHERE job_id LIKE 'job-%') + (SELECT count(*) FROM worker_decision_log WHERE job_id LIKE 'job-%') +
		(SELECT count(*) FROM wait_leases WHERE worker_job_id LIKE 'job-%' AND status = 'armed')`).Scan(&left))
	if left != 0 {
		t.Fatalf("ended jobs have %d open records after the upgrade", left)
	}

	tx, err := upgraded.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	rc := questionrelations.ReaderContext{Tx: tx, Reach: recordrelations.Reach{
		Topology: recordrelations.Topology{SessionID: parentID}, Kinds: recordrelations.AllKinds(),
	}}
	finished := func(equal map[string]any) map[string]recordrelations.EventsRow {
		t.Helper()
		rows, gaps, err := questionrelations.ReadEvents(ctx, rc, recordrelations.Request{Equal: equal})
		testutil.FailErr(t, "read events", err)
		if len(gaps) != 0 {
			t.Fatalf("events are incomplete: %+v", gaps)
		}
		out := map[string]recordrelations.EventsRow{}
		for _, row := range rows {
			if row.Kind == "scan_finished" && row.TaskId != nil && outcomes[*row.TaskId] != "" {
				if _, twice := out[*row.TaskId]; twice {
					t.Fatalf("%s ended twice", *row.TaskId)
				}
				out[*row.TaskId] = row
			}
		}
		return out
	}
	all := finished(nil)
	for id, outcome := range outcomes {
		row, ok := all[id]
		if !ok || row.TaskOutcome == nil || *row.TaskOutcome != outcome {
			t.Fatalf("%s reads as %+v, want one end as %s", id, row, outcome)
		}
		if same := finished(map[string]any{"epoch": row.Epoch}); len(same) != len(outcomes) {
			t.Fatalf("epoch %s, as a row names it, selects %d ends, want %d", row.Epoch, len(same), len(outcomes))
		}
		bounds, recorded, err := questionledgers.ReadTaskBoundsTx(ctx, tx, id, parentID, activeEpoch(t, tx), "coordination,session")
		testutil.FailErr(t, "read bounds of "+id, err)
		if !recorded || bounds.Settled == nil || row.Seq <= bounds.Started || row.Seq > *bounds.Settled {
			t.Fatalf("%s ended at %d, outside its bounds %+v", id, row.Seq, bounds)
		}
		testutil.FailErr(t, "write the end of "+id+" again", questionledgers.AppendEventTx(ctx, tx, questionledgers.EventInput{
			Kind: "scan_finished", TaskID: id, SourceRecordID: id, TaskOutcome: outcome,
		}))
	}
	if again := finished(nil); len(again) != len(all) {
		t.Fatalf("writing the ends again made %d events of %d", len(again), len(all))
	}
}

func activeEpoch(t *testing.T, tx *sql.Tx) string {
	t.Helper()
	epoch, ok, err := questionledgers.ActiveEpochTx(t.Context(), tx)
	testutil.FailErr(t, "read ledger epoch", err)
	if !ok {
		t.Fatal("the upgraded store has no ledger epoch")
	}
	return epoch
}

// An upgrade that a stored decision stops names the row, so a person can act on it.
func TestTheUpgradeNamesTheDecisionItCannotRead(t *testing.T) {
	path, conn, projectID, parentID := releasedStore(t)
	seedReleased(t, conn,
		[]any{releasedChildSQL, "child-odd", parentID},
		[]any{releasedJobSQL, "job-odd", projectID, parentID, "child-odd", api.WorkerStatusHeld, "ws-odd"},
		[]any{releasedDecisionSQL, "child-odd", "job-odd", `[]`},
	)
	testutil.FailErr(t, "close released store", conn.Close())
	err := db.UpgradeStaged(t.Context(), path)
	if err == nil || !strings.Contains(err.Error(), "job-odd") || !strings.Contains(err.Error(), "child-odd") {
		t.Fatalf("upgrade with an unreadable decision = %v, want the job and the session named", err)
	}
}

// A decision that a released build left open is in the ledger after the upgrade,
// with an ID, its opening and its event, and later events follow it.
func TestAReleasedOpenDecisionJoinsTheLedger(t *testing.T) {
	dbPath, conn, projectID, parentID := releasedStore(t)
	const (
		childID = "v102-child-sess"
		jobID   = "v102-worker-job"
	)
	_, err := conn.Exec(`
		INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, title, created_at, updated_at, activity_at)
		SELECT ?, project_id, owner_person_id, posture, id, 'v1.0.2 child worker', '2026-10-01T00:00:00Z', '2026-10-01T00:00:00Z', '2026-10-01T00:00:00Z'
		FROM sessions WHERE id = ?`,
		childID, parentID)
	testutil.FailErr(t, "seed v1.0.2 child session", err)

	_, err = conn.Exec(`
		INSERT INTO worker_jobs (
			id, project_id, parent_session_id, child_session_id,
			agent_type, status, prompt, brief, workspace_key, created_at
		) VALUES (?, ?, ?, ?, 'implementer', 'held', 'v1.0.2 prompt', 'v1.0.2 brief', 'ws-v102', '2026-10-01T00:00:01Z')`,
		jobID, projectID, parentID, childID)
	testutil.FailErr(t, "seed v1.0.2 worker job", err)

	// Shipped v1.0.2 decision JSON had no decision_id field.
	legacyDecisionJSON := `{"worker_id":"` + jobID + `","child_session_id":"` + childID + `","question":"Should we keep the legacy API?","options":["keep","remove"],"blocker_class":"design","artifact_ids":["art-v102-1"]}`
	_, err = conn.Exec(`
		INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at)
		VALUES (?, ?, ?, '2026-10-01T00:00:02Z')`,
		childID, jobID, legacyDecisionJSON)
	testutil.FailErr(t, "seed v1.0.2 active worker_decision", err)

	testutil.FailErr(t, "close v1.0.2 corpus store before upgrade", conn.Close())

	testutil.FailErr(t, "upgrade v1.0.2 store", db.UpgradeStaged(t.Context(), dbPath))

	upgraded, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()

	var upgradedJSON, outcomeID string
	testutil.FailErr(t, "read upgraded worker_decision",
		upgraded.QueryRow(`SELECT decision_json, id FROM worker_decisions WHERE child_session_id = ?`, childID).Scan(&upgradedJSON, &outcomeID))
	var decoded map[string]any
	testutil.FailErr(t, "decode upgraded worker_decision", json.Unmarshal([]byte(upgradedJSON), &decoded))
	decisionID, _ := decoded["decision_id"].(string)
	if strings.TrimSpace(decisionID) == "" {
		t.Fatalf("upgraded active decision missing decision_id: %s", upgradedJSON)
	}
	if decisionID != outcomeID {
		t.Fatalf("upgraded decision %q has delivery identity %q", decisionID, outcomeID)
	}
	if decoded["question"] != "Should we keep the legacy API?" {
		t.Fatalf("upgraded active decision question = %v, want preserved question", decoded["question"])
	}

	var transition, loggedQuestion, loggedBlocker string
	testutil.FailErr(t, "read backfilled worker_decision_log",
		upgraded.QueryRow(`
			SELECT transition, question, blocker_class
			FROM worker_decision_log
			WHERE decision_id = ?`, decisionID).Scan(&transition, &loggedQuestion, &loggedBlocker))
	if transition != "opened" || loggedQuestion != "Should we keep the legacy API?" || loggedBlocker != "design" {
		t.Fatalf("backfilled decision log = (%q, %q, %q), want (opened, question, design)", transition, loggedQuestion, loggedBlocker)
	}

	var eventCount, audienceCount int
	testutil.FailErr(t, "count backfilled decision_opened events",
		upgraded.QueryRow(`
			SELECT COUNT(*) FROM event_log
			WHERE kind = 'decision_opened' AND task_id = ? AND requirement_id = ?`,
			jobID, decisionID).Scan(&eventCount))
	if eventCount != 1 {
		t.Fatalf("decision_opened event count = %d, want 1", eventCount)
	}
	testutil.FailErr(t, "count backfilled audience rows",
		upgraded.QueryRow(`
			SELECT COUNT(*) FROM event_log_audience a
			JOIN event_log e ON e.global_seq = a.global_seq
			WHERE e.kind = 'decision_opened' AND e.requirement_id = ?
			  AND a.session_id IN (?, ?)`,
			decisionID, parentID, childID).Scan(&audienceCount))
	if audienceCount != 2 {
		t.Fatalf("decision_opened audience count = %d, want 2 (parent + child)", audienceCount)
	}

	// The ledger takes the upgraded event for its own: the same opening is a
	// repeat, and the next event follows it for both readers.
	tx, err := upgraded.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin ledger transaction", err)
	defer func() { _ = tx.Rollback() }()
	opening := questionledgers.EventInput{
		Kind: "decision_opened", TaskID: jobID, RequirementID: decisionID, SourceRecordID: decisionID,
		RequirementState: string(questionledgers.ReqOpen),
	}
	testutil.FailErr(t, "read round of the upgraded event", tx.QueryRow(
		`SELECT round FROM event_log WHERE requirement_id = ?`, decisionID).Scan(&opening.Round))
	basis, _ := questionledgers.CanonicalBasis(nil)
	requirePlace := func(source string, want int64) {
		t.Helper()
		for _, reader := range []string{parentID, childID} {
			var place int64
			testutil.FailErr(t, "read the place of "+source, tx.QueryRow(`
				SELECT s.seq
				FROM event_log e
				JOIN event_log_visible_seq s ON s.global_seq = e.global_seq
				JOIN event_log_visibility_epochs v ON v.visible_epoch = s.visible_epoch
				WHERE e.source_record_id = ? AND v.session_id = ? AND v.basis_key = ?`,
				source, reader, basis).Scan(&place))
			if place != want {
				t.Fatalf("place of %s for %s = %d, want %d", source, reader, place, want)
			}
		}
	}
	testutil.FailErr(t, "repeat the upgraded event", questionledgers.AppendEventTx(t.Context(), tx, opening))
	requirePlace(decisionID, 1)
	opening.RequirementID, opening.SourceRecordID = "later", "later"
	testutil.FailErr(t, "append after the upgraded event", questionledgers.AppendEventTx(t.Context(), tx, opening))
	requirePlace("later", 2)
	testutil.FailErr(t, "end ledger transaction", tx.Rollback())
}
