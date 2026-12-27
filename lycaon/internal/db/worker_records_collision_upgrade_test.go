package db

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A revision-4 store (v1.0.3-rc1) with long agent_type names that truncate to
// the same 64-character prefix (including crossing the -9 to -10 digit boundary)
// upgrades cleanly without violating UNIQUE (session_id, name).
func TestWorkerRecordsUpgradeLongCollidingAgentNamesFromRevision4(t *testing.T) {
	dbPath := copyCorpusStore(t, "1.0.3-rc1")
	conn, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open revision 4 store", err)

	var projectID, sessionID string
	err = conn.QueryRow(`SELECT project_id, id FROM sessions WHERE parent_session_id IS NULL LIMIT 1`).Scan(&projectID, &sessionID)
	testutil.FailErr(t, "find root session", err)

	prefix := strings.Repeat("a", 63)
	// Seed 11 distinct long agent_type names sharing the same 63-rune prefix so:
	// - the first two collide on <62a>-1,
	// - the 10th crosses from 1-digit (-9, 62-rune prefix) to 2-digit (-10, 61-rune prefix),
	// - the 11th collides on <61a>-10 and advances to <61a>-11.
	for i := 1; i <= 11; i++ {
		jobID := fmt.Sprintf("long-agent-job-%02d", i)
		agentType := fmt.Sprintf("%s-suffix-%02d", prefix, i)
		createdAt := fmt.Sprintf("2026-10-01T00:00:%02dZ", i)
		_, err := conn.Exec(`INSERT INTO worker_jobs (
			id, project_id, parent_session_id, agent_type, scope_json, brief, status, execution_target, created_at
		) VALUES (?, ?, ?, ?, '{"mode":"read"}', 'long name test', 'complete', 'local', ?)`,
			jobID, projectID, sessionID, agentType, createdAt)
		testutil.FailErr(t, "seed long agent job "+jobID, err)
	}
	// Seed two non-colliding short names to confirm unchanged numbering.
	for i := 1; i <= 2; i++ {
		jobID := fmt.Sprintf("short-agent-job-%02d", i)
		createdAt := fmt.Sprintf("2026-10-01T00:01:%02dZ", i)
		_, err := conn.Exec(`INSERT INTO worker_jobs (
			id, project_id, parent_session_id, agent_type, scope_json, brief, status, execution_target, created_at
		) VALUES (?, ?, ?, 'short-reviewer', '{"mode":"read"}', 'short name test', 'complete', 'local', ?)`,
			jobID, projectID, sessionID, createdAt)
		testutil.FailErr(t, "seed short agent job "+jobID, err)
	}
	testutil.FailErr(t, "close seeded store before upgrade", conn.Close())

	testutil.FailErr(t, "upgrade revision 4 store", UpgradeStaged(t.Context(), dbPath))

	upgraded, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open upgraded store", err)
	defer func() { _ = upgraded.Close() }()

	plan, err := PlanUpgrade(t.Context(), upgraded)
	testutil.FailErr(t, "PlanUpgrade after upgrade", err)
	if plan.Required() {
		t.Fatalf("upgraded store still requires upgrade: %+v", plan)
	}

	rows, err := upgraded.Query(`SELECT w.name, r.job_id
		FROM workers w
		JOIN worker_rounds r ON r.worker_id = w.id
		WHERE w.session_id = ? AND (r.job_id LIKE 'long-agent-job-%' OR r.job_id LIKE 'short-agent-job-%')
		ORDER BY r.job_id`, sessionID)
	testutil.FailErr(t, "query migrated workers", err)
	defer func() { _ = rows.Close() }()

	got := map[string]string{}
	seenNames := map[string]bool{}
	for rows.Next() {
		var name, jobID string
		testutil.FailErr(t, "scan migrated worker", rows.Scan(&name, &jobID))
		if utf8.RuneCountInString(name) > 64 {
			t.Fatalf("worker %s name %q exceeds 64 runes", jobID, name)
		}
		if seenNames[name] {
			t.Fatalf("duplicate worker name %q", name)
		}
		seenNames[name] = true
		got[jobID] = name
	}
	testutil.FailErr(t, "rows.Err", rows.Err())

	wantPrefix62 := strings.Repeat("a", 62)
	wantPrefix61 := strings.Repeat("a", 61)
	for i := 1; i <= 9; i++ {
		jobID := fmt.Sprintf("long-agent-job-%02d", i)
		want := fmt.Sprintf("%s-%d", wantPrefix62, i)
		if got[jobID] != want {
			t.Fatalf("%s name = %q, want %q", jobID, got[jobID], want)
		}
	}
	for i := 10; i <= 11; i++ {
		jobID := fmt.Sprintf("long-agent-job-%02d", i)
		want := fmt.Sprintf("%s-%d", wantPrefix61, i)
		if got[jobID] != want {
			t.Fatalf("%s name = %q, want %q", jobID, got[jobID], want)
		}
	}
	if got["short-agent-job-01"] != "short-reviewer-1" || got["short-agent-job-02"] != "short-reviewer-2" {
		t.Fatalf("short agent names = (%q, %q), want (short-reviewer-1, short-reviewer-2)", got["short-agent-job-01"], got["short-agent-job-02"])
	}
}
