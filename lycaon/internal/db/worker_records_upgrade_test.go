package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/testutil"
)

// seedReleasedJobs adds to a released store the jobs of one chat at three times:
// repeated rounds in one child chat, waiting consumers, and damaged or foreign rows.
func seedReleasedJobs(t *testing.T, path, t1, t2, t3 string) {
	t.Helper()
	src, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	var project, owner string
	testutil.FailErr(t, "read project", src.QueryRowContext(t.Context(), `SELECT id FROM projects LIMIT 1`).Scan(&project))
	testutil.FailErr(t, "read owner", src.QueryRowContext(t.Context(), `SELECT id FROM people LIMIT 1`).Scan(&owner))
	exec := func(label, query string, args ...any) {
		t.Helper()
		_, err := src.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, label, err)
	}
	session := func(id string, parent any) {
		exec("insert session "+id, `INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, created_at, activity_at, updated_at)
			VALUES (?, ?, ?, 'build', ?, ?, ?, ?)`, id, project, owner, parent, t1, t1, t1)
	}
	job := func(id string, parent, child any, agent, status, created string, completed any, merge any) {
		exec("insert job "+id, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, scope_json, created_at, completed_at, merge_status)
			VALUES (?, ?, ?, ?, ?, ?, 'prompt', 'brief of '||?, '{"mode":"write"}', ?, ?, ?)`, id, project, parent, child, agent, status, id, created, completed, merge)
	}
	session("parent", nil)
	session("other-parent", nil)
	session("child-1", "parent")
	session("foreign-child", "other-parent")
	job("j1", "parent", "child-1", "implementer", "complete", t1, t1, "merged")
	exec("insert result", `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('r1', 'j1', 'complete', ?)`, t1)
	exec("insert landed", `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('l1', 'j1', '/repo', ?)`, t1)
	job("j2", "parent", "child-1", "implementer", "running", t2, nil, nil)
	job("j3", "parent", "child-1", "implementer", "pending", t3, nil, nil)
	job("j4", "parent", nil, "implementer", "held", t3, nil, nil)
	exec("insert prerequisite", `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('j4', 'j1')`)
	// Released builds left a consumer waiting on its prerequisite pending.
	job("j9", "parent", nil, "researcher", "pending", t3, nil, nil)
	exec("insert pending prerequisite", `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('j9', 'j1')`)
	job("j5", "parent", "foreign-child", "repo-researcher", "complete", t2, t2, nil)
	job("j6", nil, nil, "implementer", "complete", t1, t1, nil)
	job("j7", "parent", nil, "  ", "complete", t1, t1, nil)
	job("j8", "parent", nil, strings.Repeat("é", 70), "complete", t1, t1, nil)
	exec("seed released scopes", `UPDATE worker_jobs SET scope_json='{"mode":"edit","paths":["src/a.go"]}' WHERE id IN ('j4','j7')`)
	exec("preserve damaged shape", `UPDATE worker_jobs SET scope_json='[]' WHERE id='j8'`)
	exec("shared folder", "UPDATE worker_jobs SET workspace_relpath = 'worker-branches/shared' WHERE id IN ('j1', 'j2')")
	exec("single folder", "UPDATE worker_jobs SET workspace_relpath = 'worker-branches/sole' WHERE id = 'j7'")
	testutil.FailErr(t, "close released store", src.Close())
}

// Released jobs become workers: one per child session, one per job without a
// child session, named from the agent. A later job on the same child settles
// the earlier open round; only receipted landings become dispositions; held
// prerequisites carry over; jobs of deleted sessions get no worker. A blank
// agent type becomes "worker", and long names keep whole characters.
func TestReleasedJobsBecomeWorkers(t *testing.T) {
	original, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.1", "store.db"))
	testutil.FailErr(t, "read released corpus", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released corpus", os.WriteFile(path, original, 0600))
	const (
		t1 = "2026-10-01T10:00:00Z"
		t2 = "2026-10-01T10:05:00Z"
		t3 = "2026-10-01T10:09:00Z"
	)
	seedReleasedJobs(t, path, t1, t2, t3)

	testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), path))
	reader, err := OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "open upgraded store", err)
	defer reader.Close()

	for _, id := range []string{"j4", "j7"} {
		var jobMode, scopePath, workerMode string
		testutil.FailErr(t, "read migrated scope", reader.QueryRowContext(t.Context(), `SELECT json_extract(j.scope_json,'$.mode'),json_extract(j.scope_json,'$.paths[0]'),w.scope_mode FROM worker_jobs j JOIN worker_rounds r ON j.id=r.job_id JOIN workers w ON w.id=r.worker_id WHERE j.id=?`, id).Scan(&jobMode, &scopePath, &workerMode))
		if jobMode != "read" || workerMode != jobMode || scopePath != "src/a.go" {
			t.Errorf("%s migrated to job %q, worker %q, path %q", id, jobMode, workerMode, scopePath)
		}
	}
	var damaged string
	testutil.FailErr(t, "read damaged scope", reader.QueryRowContext(t.Context(), `SELECT scope_json FROM worker_jobs WHERE id='j8'`).Scan(&damaged))
	if damaged != "[]" {
		t.Fatalf("migration guessed scope %q", damaged)
	}
	for id, holders := range map[string]int64{"j1": 2, "j7": 1, "j8": 0} {
		round, err := New(reader).GetWorkerRoundByJob(t.Context(), id)
		testutil.FailErr(t, "read migrated checkpoint evidence", err)
		if !round.SettledAt.Valid || round.CheckpointID.Valid || !round.LegacyFolderHolders.Valid || round.LegacyFolderHolders.Int64 != holders {
			t.Fatalf("migrated %s = %+v, want %d folder holders and no recorded checkpoint", id, round, holders)
		}
	}

	workers := map[string]string{}
	agents := map[string]string{}
	func() {
		rows, err := reader.QueryContext(t.Context(), `SELECT name, id, agent_type, COALESCE(child_session_id, ''), scope_mode, json_extract(charter_json, '$.goal') FROM workers WHERE session_id = 'parent' ORDER BY name`)
		testutil.FailErr(t, "read workers", err)
		defer func() { testutil.FailErr(t, "close workers", rows.Close()) }()
		for rows.Next() {
			var name, id, agent, child, scope, goal string
			testutil.FailErr(t, "scan worker", rows.Scan(&name, &id, &agent, &child, &scope, &goal))
			workers[name] = id
			agents[name] = agent
			switch name {
			case "implementer-1":
				if child != "child-1" || scope != "write" || goal != "brief of j3" {
					t.Fatalf("implementer-1 = child %q scope %q goal %q", child, scope, goal)
				}
			case "repo-researcher-1":
				if child != "" {
					t.Fatalf("a child of another session was bound: %q", child)
				}
			}
		}
		testutil.FailErr(t, "iterate workers", rows.Err())
	}()
	long := strings.Repeat("é", 62) + "-1"
	if len(workers) != 6 || workers["implementer-1"] == "" || workers["implementer-2"] == "" || workers["repo-researcher-1"] == "" ||
		agents["worker-1"] != "worker" || workers[long] == "" {
		t.Fatalf("workers = %v agents = %v", workers, agents)
	}

	type round struct {
		ordinal int
		job     string
		settled sql.NullString
	}
	var rounds []round
	func() {
		rows, err := reader.QueryContext(t.Context(), `SELECT ordinal, job_id, settled_at FROM worker_rounds WHERE worker_id = ? ORDER BY ordinal`, workers["implementer-1"])
		testutil.FailErr(t, "read rounds", err)
		defer func() { testutil.FailErr(t, "close rounds", rows.Close()) }()
		for rows.Next() {
			var r round
			testutil.FailErr(t, "scan round", rows.Scan(&r.ordinal, &r.job, &r.settled))
			rounds = append(rounds, r)
		}
		testutil.FailErr(t, "iterate rounds", rows.Err())
	}()
	if len(rounds) != 3 || rounds[0].job != "j1" || rounds[0].settled.String != t1 ||
		rounds[1].job != "j2" || rounds[1].settled.String != t3 || rounds[2].job != "j3" || rounds[2].settled.Valid {
		t.Fatalf("rounds = %+v", rounds)
	}

	var state, landed string
	var accounted sql.NullString
	testutil.FailErr(t, "read disposition", reader.QueryRowContext(t.Context(),
		`SELECT change_state, COALESCE(landed_change_id, ''), accounted_at FROM worker_result_dispositions WHERE result_id = 'r1'`).Scan(&state, &landed, &accounted))
	if state != "landed" || landed != "l1" || accounted.Valid {
		t.Fatalf("r1 disposition = %s %s accounted %v", state, landed, accounted)
	}
	var dependencies int
	testutil.FailErr(t, "count all dependencies", reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_dependencies`).Scan(&dependencies))
	if dependencies != 2 {
		t.Fatalf("dependencies = %d, want the held and the pending consumer's", dependencies)
	}
	var dispositions, producers, orphanRounds, receipts int
	testutil.FailErr(t, "count dispositions", reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_result_dispositions`).Scan(&dispositions))
	testutil.FailErr(t, "count dependencies", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM worker_dependencies WHERE worker_id = ? AND producer_worker_id = ?`, workers["implementer-2"], workers["implementer-1"]).Scan(&producers))
	testutil.FailErr(t, "count orphan rounds", reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_rounds WHERE job_id = 'j6'`).Scan(&orphanRounds))
	testutil.FailErr(t, "count receipts", reader.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_operations`).Scan(&receipts))
	if dispositions != 2 || producers != 1 || orphanRounds != 0 || receipts != 0 {
		t.Fatalf("dispositions %d, prerequisites %d, orphan rounds %d, receipts %d", dispositions, producers, orphanRounds, receipts)
	}

	// The corpus's own completed job became a worker with one settled round
	// recorded as accounted so upgraded sessions do not appear as needing the coordinator.
	var released int
	testutil.FailErr(t, "count released worker", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM worker_rounds r
		 JOIN workers w ON w.id = r.worker_id
		 JOIN worker_results res ON res.worker_job_id = r.job_id
		 JOIN worker_result_dispositions d ON d.result_id = res.id
		 WHERE r.job_id = '5e9f4f43-19b5-462a-98c1-2296f013dc94' AND r.settled_at IS NOT NULL
		   AND w.child_session_id = '06ed0263-4b18-4402-8ad3-4c924f8ff354'
		   AND d.accounted_at IS NOT NULL`).Scan(&released))
	if released != 1 {
		t.Fatalf("released corpus job accounted rounds = %d", released)
	}
	testutil.FailErr(t, "upgrade again", UpgradeStaged(t.Context(), path))
}

// A released store says of a held job only that it is held. The upgrade says
// what each one waits for, and holds what is ready in a paused run.
func TestUpgradeSaysWhatEachHeldJobWaitsFor(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(corpusDir(), "1.0.2", "store.db"))
	testutil.FailErr(t, "read released store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))
	src, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	exec := func(label, query string, args ...any) {
		t.Helper()
		_, err := src.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, label, err)
	}
	var project, owner string
	testutil.FailErr(t, "read project", src.QueryRowContext(t.Context(), `SELECT id FROM projects LIMIT 1`).Scan(&project))
	testutil.FailErr(t, "read owner", src.QueryRowContext(t.Context(), `SELECT id FROM people LIMIT 1`).Scan(&owner))
	const at = "2026-10-01T10:00:00Z"
	for _, status := range []string{"paused", "running"} {
		exec("insert session", `INSERT INTO sessions (id, project_id, owner_person_id, posture, created_at, activity_at, updated_at)
			VALUES (?, ?, ?, 'build', ?, ?, ?)`, "chat-"+status, project, owner, at, at, at)
		exec("insert run", `INSERT INTO workflow_runs (id, session_id, project_id, workflow_id, workflow_version, current_phase, status, created_at, updated_at)
			VALUES (?, ?, ?, 'plan', '1.0.0', 'plan', ?, ?, ?)`, "run-"+status, "chat-"+status, project, status, at, at)
	}
	want := map[string][2]string{}
	job := func(id, run, status, result string, wantStatus, wantReason string) {
		t.Helper()
		exec("insert job "+id, `INSERT INTO worker_jobs (id, project_id, parent_session_id, workflow_run_id, agent_type, status, prompt, brief, result_json, created_at)
			VALUES (?, ?, ?, ?, 'implementer', ?, 'prompt', 'brief', NULLIF(?, ''), ?)`, id, project, "chat-"+run, "run-"+run, status, result, at)
		want[id] = [2]string{wantStatus, wantReason}
	}
	const asked = `{"status":"needs_decision"}`
	job("held-by-pause", "paused", "held", "", "held", "pause")
	job("asked-in-paused", "paused", "held", asked, "held", "decision")
	job("ready-in-paused", "paused", "pending", "", "held", "pause")
	job("running-in-paused", "paused", "running", "", "running", "")
	job("asked-in-running", "running", "held", asked, "held", "decision")
	job("ready-in-running", "running", "pending", "", "pending", "")
	testutil.FailErr(t, "close released store", src.Close())

	testutil.FailErr(t, "upgrade", UpgradeStaged(t.Context(), path))
	reader, err := OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "open upgraded store", err)
	defer reader.Close()
	for id, expected := range want {
		var got [2]string
		testutil.FailErr(t, "read "+id, reader.QueryRowContext(t.Context(),
			`SELECT status, hold_reason FROM worker_jobs WHERE id = ?`, id).Scan(&got[0], &got[1]))
		if got != expected {
			t.Errorf("%s = %v, want %v", id, got, expected)
		}
	}
	for run, holds := range map[string]bool{"run-paused": true, "run-running": false} {
		var got bool
		testutil.FailErr(t, "read "+run, reader.QueryRowContext(t.Context(), `SELECT holds_workers FROM workflow_runs WHERE id = ?`, run).Scan(&got))
		if got != holds {
			t.Errorf("%s holds its workers = %t, want %t", run, got, holds)
		}
	}
}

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
			id, project_id, parent_session_id, agent_type, scope_json, prompt, brief, status, execution_target, created_at
		) VALUES (?, ?, ?, ?, '{"mode":"read"}', 'p', 'long name test', 'complete', 'local', ?)`,
			jobID, projectID, sessionID, agentType, createdAt)
		testutil.FailErr(t, "seed long agent job "+jobID, err)
	}
	// Seed two non-colliding short names to confirm unchanged numbering.
	for i := 1; i <= 2; i++ {
		jobID := fmt.Sprintf("short-agent-job-%02d", i)
		createdAt := fmt.Sprintf("2026-10-01T00:01:%02dZ", i)
		_, err := conn.Exec(`INSERT INTO worker_jobs (
			id, project_id, parent_session_id, agent_type, scope_json, prompt, brief, status, execution_target, created_at
		) VALUES (?, ?, ?, 'short-reviewer', '{"mode":"read"}', 'p', 'short name test', 'complete', 'local', ?)`,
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

// A page limit on the outer query does not bound the work of assembling
// a joined view. Check the reads inside the plan as well as the first seek.
func TestWorkerHistoryUsesScopedSeeks(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "history.db"))
	testutil.FailErr(t, "open worker history", err)
	t.Cleanup(func() { _ = store.Close() })

	for _, tc := range []struct {
		name, query, key string
		args             []any
	}{
		{"job", readWorkerRoundByJob, "job_id", []any{"job"}},
		{"wire", getWorkerRoundWireByJob, "job_id", []any{"job"}},
		{"history", listWorkerRounds, "worker_id", []any{"worker"}},
		{"page", listWorkerRoundsBefore, "worker_id", []any{"worker", 100, 20}},
		{"latest", getLatestSettledWorkerResultRound, "worker_id", []any{"worker"}},
		{"previous change", getLatestSettledChangedWorkerRoundBefore, "worker_id", []any{"worker", 100}},
		{"summary", getWorkerStateSummary, "worker_id", []any{"worker"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := store.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			testutil.FailErr(t, "explain worker history", err)
			defer func() { _ = rows.Close() }()
			var plan []string
			var scoped, unbounded bool
			for rows.Next() {
				var id, parent, unused int
				var detail string
				testutil.FailErr(t, "read history plan", rows.Scan(&id, &parent, &unused, &detail))
				plan = append(plan, detail)
				if strings.HasPrefix(detail, "SEARCH ") && strings.Contains(detail, "("+tc.key+"=?") {
					scoped = true
				}
				if strings.HasPrefix(detail, "SCAN ") || strings.Contains(detail, "TEMP B-TREE") {
					unbounded = true
				}
			}
			testutil.FailErr(t, "finish history plan", rows.Err())
			if !scoped || unbounded {
				t.Fatalf("expected a seek by %s without a scan or sort:\n%s", tc.key, strings.Join(plan, "\n"))
			}
		})
	}
}

func TestUpgradeFailedStackedJobHasResultAndClearsQuestionAndReceiptOn102Store(t *testing.T) {
	path := copyReleasedStore(t, "1.0.2")
	src, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open 1.0.2 store", err)
	var project, owner string
	testutil.FailErr(t, "read project", src.QueryRowContext(t.Context(), `SELECT id FROM projects LIMIT 1`).Scan(&project))
	testutil.FailErr(t, "read owner", src.QueryRowContext(t.Context(), `SELECT id FROM people LIMIT 1`).Scan(&owner))
	const (
		t1 = "2026-10-02T10:00:00Z"
		t2 = "2026-10-02T10:05:00Z"
	)
	exec := func(label, query string, args ...any) {
		t.Helper()
		_, err := src.ExecContext(t.Context(), query, args...)
		testutil.FailErr(t, label, err)
	}
	exec("insert parent session", `INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, created_at, activity_at, updated_at)
		VALUES ('sess-388', ?, ?, 'build', NULL, ?, ?, ?)`, project, owner, t1, t1, t1)
	exec("insert child bad", `INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, created_at, activity_at, updated_at)
		VALUES ('child-388-bad', ?, ?, 'build', 'sess-388', ?, ?, ?)`, project, owner, t1, t1, t1)
	exec("insert child good", `INSERT INTO sessions (id, project_id, owner_person_id, posture, parent_session_id, created_at, activity_at, updated_at)
		VALUES ('child-388-good', ?, ?, 'build', 'sess-388', ?, ?, ?)`, project, owner, t1, t1, t1)

	// Base job with a valid result.
	exec("insert base job", `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, scope_json, merge_status, workspace_relpath, created_at, completed_at)
		VALUES ('job-388-base', ?, 'sess-388', 'implementer', 'complete', 'p', 'base', '{"mode":"write"}', 'pending', 'worker-branches/job-388-base', ?, ?)`, project, t1, t1)
	exec("insert base result", `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-388-base', 'job-388-base', 'complete', ?)`, t1)

	// Asking job whose base is missing, with an open question and an earlier outcome receipt.
	exec("insert bad asking job", `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, scope_json, result_json, created_at)
		VALUES ('job-388-missing-base', ?, 'sess-388', 'child-388-bad', 'implementer', 'held', 'p', 'ask bad', '{"mode":"write","base_overlay_id":"missing-base-id"}', '{"status":"needs_decision"}', ?)`, project, t2)
	exec("insert bad decision", `INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at)
		VALUES ('child-388-bad', 'job-388-missing-base', '{"question":"proceed?"}', ?)`, t2)
	exec("insert bad delivery", `INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at)
		VALUES ('job-388-missing-base', ?)`, t2)

	// Second asking job with a valid base, open question, and receipt.
	exec("insert good asking job", `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, scope_json, result_json, created_at)
		VALUES ('job-388-good-base', ?, 'sess-388', 'child-388-good', 'implementer', 'held', 'p', 'ask good', '{"mode":"write","base_overlay_id":"job-388-base"}', '{"status":"needs_decision"}', ?)`, project, t2)
	exec("insert good decision", `INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at)
		VALUES ('child-388-good', 'job-388-good-base', '{"question":"continue?"}', ?)`, t2)
	exec("insert good delivery", `INSERT INTO worker_outcome_deliveries (worker_job_id, delivered_at)
		VALUES ('job-388-good-base', ?)`, t2)
	testutil.FailErr(t, "close 1.0.2 store", src.Close())

	testutil.FailErr(t, "upgrade 1.0.2 store", UpgradeStaged(t.Context(), path))
	reader, err := OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "open upgraded 1.0.2 store", err)
	defer reader.Close()

	// Missing-base job is failed with its reason, has one failed result, no open question, and no delivery receipt.
	var badStatus, badErr string
	testutil.FailErr(t, "read bad job", reader.QueryRowContext(t.Context(),
		`SELECT status, COALESCE(error, '') FROM worker_jobs WHERE id = 'job-388-missing-base'`).Scan(&badStatus, &badErr))
	if badStatus != "failed" || badErr != "stacked base unavailable during upgrade" {
		t.Fatalf("bad job = (%q, %q), want (failed, stacked base unavailable during upgrade)", badStatus, badErr)
	}
	var badResults int
	var badResStatus, badResErr string
	testutil.FailErr(t, "read bad result", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*), COALESCE(MAX(status), ''), COALESCE(MAX(error), '') FROM worker_results WHERE worker_job_id = 'job-388-missing-base'`).Scan(&badResults, &badResStatus, &badResErr))
	if badResults != 1 || badResStatus != "failed" || badResErr != "stacked base unavailable during upgrade" {
		t.Fatalf("bad job results = (count=%d, status=%q, err=%q), want (1, failed, stacked base unavailable during upgrade)", badResults, badResStatus, badResErr)
	}
	var badDecisions, badDeliveries int
	testutil.FailErr(t, "count bad decisions", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM worker_decisions WHERE job_id = 'job-388-missing-base'`).Scan(&badDecisions))
	testutil.FailErr(t, "count bad deliveries", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM worker_current_outcomes WHERE worker_job_id = 'job-388-missing-base' AND delivered_at IS NOT NULL`).Scan(&badDeliveries))
	if badDecisions != 0 || badDeliveries != 0 {
		t.Fatalf("bad job after upgrade: decisions=%d deliveries=%d, want 0 and 0", badDecisions, badDeliveries)
	}
	// Undelivered terminal outcomes include the failed job.
	var undelivered int
	testutil.FailErr(t, "count undelivered bad job", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM worker_current_outcomes WHERE worker_job_id = 'job-388-missing-base' AND outcome_kind = 'result' AND delivered_at IS NULL`).Scan(&undelivered))
	if undelivered != 1 {
		t.Fatalf("bad job undelivered count = %d, want 1", undelivered)
	}

	// Good-base job kept its held status, open question, and receipt.
	var goodStatus string
	var goodDecisions, goodDeliveries int
	testutil.FailErr(t, "read good job", reader.QueryRowContext(t.Context(),
		`SELECT status FROM worker_jobs WHERE id = 'job-388-good-base'`).Scan(&goodStatus))
	testutil.FailErr(t, "count good decisions", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM worker_decisions WHERE job_id = 'job-388-good-base'`).Scan(&goodDecisions))
	testutil.FailErr(t, "count good deliveries", reader.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM worker_current_outcomes WHERE worker_job_id = 'job-388-good-base' AND outcome_kind = 'decision' AND delivered_at IS NOT NULL`).Scan(&goodDeliveries))
	if goodStatus != "held" || goodDecisions != 1 || goodDeliveries != 1 {
		t.Fatalf("good job after upgrade = (status=%q, decisions=%d, deliveries=%d), want (held, 1, 1)", goodStatus, goodDecisions, goodDeliveries)
	}
}
