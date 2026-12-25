package db

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A shipped v1.0.2 store with an active worker_decisions request (lacking
// decision_id) and an armed wait_leases row upgrades cleanly to revision 5:
// active decisions receive a durable decision_id, opened transition in
// worker_decision_log, and decision_opened event in event_log; wait_leases
// survive intact in their released format.
func TestQuestionLedgersUpgradeFromV102WithActiveDecisionAndWaitLease(t *testing.T) {
	dbPath := copyCorpusStore(t, "1.0.2")

	conn, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open v1.0.2 corpus store", err)

	var projectID, parentID string
	testutil.FailErr(t, "find existing project and session",
		conn.QueryRow(`SELECT project_id, id FROM sessions LIMIT 1`).Scan(&projectID, &parentID))

	const (
		childID = "v102-child-sess"
		jobID   = "v102-worker-job"
		leaseID = "v102-wait-lease"
	)
	_, err = conn.Exec(`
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

	legacyCondsJSON := `[{"kind":"next_worker_done"}]`
	_, err = conn.Exec(`
		INSERT INTO wait_leases (
			id, session_id, project_id, root_session_id, tool_call_id,
			project_dir, profile_id, status, deadline_at, until_complete,
			conditions_json, reason, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tc-v102-1', '/tmp/v102', 'implement', 'armed',
		          '2026-10-01T00:05:00Z', 0, ?, 'waiting on v1.0.2 worker',
		          '2026-10-01T00:00:03Z', '2026-10-01T00:00:03Z')`,
		leaseID, parentID, projectID, parentID, legacyCondsJSON)
	testutil.FailErr(t, "seed v1.0.2 armed wait_lease", err)
	testutil.FailErr(t, "close v1.0.2 corpus store before upgrade", conn.Close())

	testutil.FailErr(t, "upgrade v1.0.2 store", UpgradeStaged(t.Context(), dbPath))

	upgraded, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()

	plan, err := PlanUpgrade(t.Context(), upgraded)
	testutil.FailErr(t, "PlanUpgrade after v1.0.2 upgrade", err)
	if plan.Required() {
		t.Fatalf("upgraded v1.0.2 store still requires upgrade: %+v", plan)
	}

	// Verify active worker_decisions row gained a durable decision_id while preserving payload.
	var upgradedJSON string
	testutil.FailErr(t, "read upgraded worker_decision",
		upgraded.QueryRow(`SELECT decision_json FROM worker_decisions WHERE child_session_id = ?`, childID).Scan(&upgradedJSON))
	var decoded map[string]any
	testutil.FailErr(t, "decode upgraded worker_decision", json.Unmarshal([]byte(upgradedJSON), &decoded))
	decisionID, _ := decoded["decision_id"].(string)
	if strings.TrimSpace(decisionID) == "" {
		t.Fatalf("upgraded active decision missing decision_id: %s", upgradedJSON)
	}
	if decoded["question"] != "Should we keep the legacy API?" {
		t.Fatalf("upgraded active decision question = %v, want preserved question", decoded["question"])
	}

	// Verify worker_decision_log backfilled the 'opened' transition.
	var transition, loggedQuestion, loggedBlocker string
	testutil.FailErr(t, "read backfilled worker_decision_log",
		upgraded.QueryRow(`
			SELECT transition, question, blocker_class
			FROM worker_decision_log
			WHERE decision_id = ?`, decisionID).Scan(&transition, &loggedQuestion, &loggedBlocker))
	if transition != "opened" || loggedQuestion != "Should we keep the legacy API?" || loggedBlocker != "design" {
		t.Fatalf("backfilled decision log = (%q, %q, %q), want (opened, question, design)", transition, loggedQuestion, loggedBlocker)
	}

	// Verify event_log + event_log_audience backfilled the decision_opened event for parent and child.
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

	// Verify the v1.0.2 armed wait_lease survived upgrade in its released format.
	var leaseStatus, conds string
	testutil.FailErr(t, "read upgraded wait_lease",
		upgraded.QueryRow(`SELECT status, conditions_json FROM wait_leases WHERE id = ?`, leaseID).Scan(&leaseStatus, &conds))
	if leaseStatus != "armed" || conds != legacyCondsJSON {
		t.Fatalf("upgraded wait_lease = (%q, %q), want (armed, %q)", leaseStatus, conds, legacyCondsJSON)
	}
}
