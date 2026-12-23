package db

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"github.com/lycaon/lycaon/internal/timelayout"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMaintenancePassPreservesProjectAndSessionHistory(t *testing.T) {
	ctx := t.Context()
	database := openTestDB(t)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	insertTestSession(t, database, "parent")
	old := timelayout.Format(time.Now().UTC().Add(-400 * 24 * time.Hour))
	_, err := database.ExecContext(ctx, `
INSERT INTO sessions(id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode)
VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'parent', ?, ?, ?, 'parent', NULL);
INSERT INTO worker_jobs(id, project_id, workspace_path, agent_type, status, prompt, brief, child_session_id, created_at, completed_at)
VALUES ('job', ?, '/tmp/project', 'implementer', 'complete', 'fixture', 'fixture', 'child', ?, ?);
INSERT INTO code_scans(id, canonical_path, categories_json, status, created_at, completed_at, trigger, reuse_key)
VALUES ('scan', '/tmp/project', '["sast"]', 'complete', ?, ?, 'write_burst', 'scan');
INSERT INTO security_full_passes(id, canonical_path, scanners_json, trigger, requested_at, started_at)
VALUES ('pass', '/tmp/project', '["lycaon-sast"]', 'manual', ?, ?);
`, testdbseed.DefaultProjectID, old, old, old, testdbseed.DefaultProjectID, old, old, old, old, old, old)
	testutil.FailErr(t, "seed retained history", err)
	_, err = database.ExecContext(ctx, `
INSERT INTO workflow_runs(id, session_id, project_id, workflow_id, workflow_version, status, current_phase, created_at, updated_at, completed_at)
VALUES ('run', 'child', ?, 'plan', '1.0.0', 'complete', 'done', ?, ?, ?);
INSERT INTO session_entries(id, session_id, ord, created_at)
VALUES ('entry', 'child', 1, ?);
INSERT INTO messages(id, entry_id, session_id, role, content, origin, authority, trust_tier, workflow_run_id, ts)
VALUES ('message', 'entry', 'child', 'user', 'retained history', 'user', 'user', 'trusted', 'run', ?);
`, testdbseed.DefaultProjectID, old, old, old, old, old)
	testutil.FailErr(t, "seed retained workflow transcript", err)

	cfg := DefaultRetention()
	cfg.IncrementalVacuumMinFreelistPages = 9999
	_, err = RunMaintenancePass(ctx, database, cfg, true)
	testutil.FailErr(t, "maintenance pass", err)
	for table, id := range map[string]string{"sessions": "child", "worker_jobs": "job", "code_scans": "scan", "security_full_passes": "pass", "workflow_runs": "run", "session_entries": "entry", "messages": "message"} {
		if !rowExists(t, database, "SELECT 1 FROM "+table+" WHERE id = ?", id) {
			t.Fatalf("%s history row %s was aged out", table, id)
		}
	}
}

func TestMaintenancePassDisabledByEnv(t *testing.T) {
	t.Setenv("LYCAON_STORE_RETENTION", "0")
	if DefaultRetention().Enabled {
		t.Fatal("retention enabled despite LYCAON_STORE_RETENTION=0")
	}
}

func TestSourceRequestRetentionKeepsRecoveryReceipts(t *testing.T) {
	database := openTestDB(t)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	old := timelayout.Format(time.Now().UTC().Add(-40 * 24 * time.Hour))
	for _, state := range []string{"completed", "canceled", "failed", "interrupted", "running"} {
		var completed any
		if state != "running" {
			completed = old
		}
		_, err := database.ExecContext(t.Context(), `INSERT INTO source_file_requests(id,project_id,person_id,operation,method,uri,body,input_digest,root_scope,state,phase,created_at,updated_at,completed_at) VALUES(?,?,(SELECT id FROM people WHERE role='owner'),'deleteProjectSource','DELETE','/source',X'','digest','root',?,'preserving',?,?,?)`, state, testdbseed.DefaultProjectID, state, old, old, completed)
		testutil.FailErr(t, "seed request", err)
	}
	_, err := purgeOperationJournals(t.Context(), database, time.Now().UTC(), DefaultOperationJournalRetention, 500)
	testutil.FailErr(t, "expire receipts", err)
	for _, state := range []string{"completed", "canceled", "failed", "interrupted", "running"} {
		var count int
		testutil.FailErr(t, "read retained receipt", database.QueryRowContext(t.Context(), `SELECT count(*) FROM source_file_requests WHERE id=?`, state).Scan(&count))
		want := 1
		if state == "completed" || state == "canceled" {
			want = 0
		}
		if count != want {
			t.Fatalf("state=%s retained=%d want=%d", state, count, want)
		}
	}
}

func TestFreshStoreUsesIncrementalAutoVacuum(t *testing.T) {
	database := openTestDB(t)
	var mode int
	testutil.FailErr(t, "read auto_vacuum", database.QueryRowContext(t.Context(), `PRAGMA auto_vacuum`).Scan(&mode))
	if mode != 2 {
		t.Fatalf("auto_vacuum=%d want incremental(2)", mode)
	}
}

func TestMaintenancePassAgesOutOnlyTerminalOperationReceipts(t *testing.T) {
	database := openTestDB(t)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	insertTestSession(t, database, "sess-1")
	old := timelayout.Format(time.Now().UTC().Add(-40 * 24 * time.Hour))
	fresh := timelayout.Format(time.Now().UTC().Add(-time.Hour))
	seedPromptSubmissionRow(t, database, "old", 1, "complete", old)
	seedPromptSubmissionRow(t, database, "fresh", 2, "complete", fresh)
	seedPromptSubmissionRow(t, database, "running", 3, "running", old)
	seedCommandInvocationRow(t, database, "command-old", old)
	for id, at := range map[string]string{"worker-op-old": old, "worker-op-fresh": fresh} {
		_, err := database.ExecContext(t.Context(), `INSERT INTO worker_operations (operation_id, session_id, kind, request_digest, receipt_json, created_at)
			VALUES (?, 'sess-1', 'instruct', 'digest', '{}', ?)`, id, at)
		testutil.FailErr(t, "insert worker operation", err)
	}

	cfg := DefaultRetention()
	cfg.IncrementalVacuumMinFreelistPages = 9999
	report, err := RunMaintenancePass(t.Context(), database, cfg, true)
	testutil.FailErr(t, "maintenance pass", err)
	if report.OperationJournals["prompt_submissions"] != 1 || report.OperationJournals["command_invocations"] != 1 ||
		report.OperationJournals["worker_operations"] != 1 || !rowExists(t, database, `SELECT 1 FROM worker_operations WHERE operation_id = 'worker-op-fresh'`) {
		t.Fatalf("journal cleanup report = %+v", report.OperationJournals)
	}
	if rowExists(t, database, `SELECT 1 FROM prompt_submissions WHERE id = 'old'`) {
		t.Fatal("expired terminal receipt remained")
	}
	for _, id := range []string{"fresh", "running"} {
		if !rowExists(t, database, `SELECT 1 FROM prompt_submissions WHERE id = ?`, id) {
			t.Fatalf("live receipt %s was removed", id)
		}
	}
}

func TestMaintenancePassKeepsReceiptsOfUnfinishedAborts(t *testing.T) {
	now := time.Now().UTC()
	old, fresh := timelayout.Format(now.Add(-40*24*time.Hour)), timelayout.Format(now.Add(-time.Hour))
	pending := []string{WorkerOperationBatchAbortIntent, WorkerOperationBatchAbortWorker, WorkerOperationBatchAbortJob, WorkerOperationCloseWorker}
	finished := append(slices.Clone(pending), WorkerOperationBatchAbortOutcome)
	for name, tc := range map[string]struct {
		kinds []string
		at    map[string]string
		want  int
	}{
		"old and unfinished":              {kinds: pending, want: len(pending)},
		"old cancellation without intent": {kinds: []string{WorkerOperationBatchAbortJob}, want: 1},
		"old and finished":                {kinds: finished, want: 0},
		"recent and finished":             {kinds: finished, at: map[string]string{"": fresh}, want: len(finished)},
		"old outcome with a recent link":  {kinds: finished, at: map[string]string{WorkerOperationBatchAbortWorker: fresh}, want: 2},
		"recent outcome of an old intent": {kinds: finished, at: map[string]string{WorkerOperationBatchAbortOutcome: fresh}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			database := openTestDB(t)
			testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
			insertTestSession(t, database, "sess-1")
			insert := func(kind, batch, worker, at string) {
				t.Helper()
				_, err := database.ExecContext(t.Context(), `INSERT INTO worker_operations (operation_id, session_id, kind, request_digest, receipt_json, created_at)
					VALUES (?, 'sess-1', ?, 'digest', json_object('batch_id', ?, 'worker_id', ?), ?)`, kind+batch, kind, batch, worker, at)
				testutil.FailErr(t, "insert "+kind, err)
			}
			for _, kind := range tc.kinds {
				insert(kind, "batch", "worker", cmp.Or(tc.at[kind], tc.at[""], old))
			}
			// Another batch's outcome settles nothing here, and its receipts expire.
			for _, kind := range finished {
				insert(kind, "other", "other-worker", old)
			}
			cfg := DefaultRetention()
			cfg.IncrementalVacuumMinFreelistPages = 9999
			// The outcome leaves a pass after the receipts it settles.
			for range 2 {
				_, err := RunMaintenancePass(t.Context(), database, cfg, true)
				testutil.FailErr(t, "maintenance pass", err)
			}
			var kept, other int
			testutil.FailErr(t, "count receipts", database.QueryRowContext(t.Context(), `SELECT
				COUNT(*) FILTER (WHERE receipt_json ->> '$.batch_id' = 'batch'),
				COUNT(*) FILTER (WHERE receipt_json ->> '$.batch_id' = 'other') FROM worker_operations`).Scan(&kept, &other))
			if kept != tc.want || other != 0 {
				t.Fatalf("receipts kept = %d want %d; finished other batch kept %d", kept, tc.want, other)
			}
		})
	}
}

func TestMaintenancePassRemovesOnlyUnreachableLLMCalls(t *testing.T) {
	database := openTestDB(t)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	insertTestSession(t, database, "sess-1")
	seedLLMCallRow(t, database, "live", testdbseed.DefaultProjectID, "sess-1", time.Now().Add(-400*24*time.Hour))
	seedLLMCallRow(t, database, "old-session", testdbseed.DefaultProjectID, "gone", time.Now().Add(-400*24*time.Hour))
	seedLLMCallRow(t, database, "orphan", "gone-project", "gone", time.Now().Add(-400*24*time.Hour))
	cfg := DefaultRetention()
	cfg.IncrementalVacuumMinFreelistPages = 9999
	report, err := RunMaintenancePass(t.Context(), database, cfg, true)
	testutil.FailErr(t, "maintenance pass", err)
	if report.OrphanLLMCalls != 1 {
		t.Fatalf("orphan calls removed=%d want 1", report.OrphanLLMCalls)
	}
	for _, id := range []string{"live", "old-session"} {
		if !rowExists(t, database, `SELECT 1 FROM llm_calls WHERE id = ?`, id) {
			t.Fatalf("cost history %s was removed", id)
		}
	}
}

func TestRollupLLMCallIDsPreservesUnselectedReceipts(t *testing.T) {
	database := openTestDB(t)
	testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
	insertTestSession(t, database, "sess-1")
	// Both fixtures share a UTC rollup day.
	old := time.Now().UTC().Add(-100 * 24 * time.Hour).Truncate(24 * time.Hour).Add(12 * time.Hour)
	seedReportedLLMCallRow(t, database, "aged-1", testdbseed.DefaultProjectID, "sess-1", "anthropic", "claude", old, 100, 20, 5_000_000)
	seedReportedLLMCallRow(t, database, "aged-2", testdbseed.DefaultProjectID, "sess-1", "anthropic", "claude", old.Add(time.Hour), 50, 10, 2_000_000)
	seedLLMCallRow(t, database, "fresh", testdbseed.DefaultProjectID, "sess-1", time.Now().Add(-time.Hour))

	seedLLMCallRow(t, database, "unselected", testdbseed.DefaultProjectID, "sess-1", old)
	selected := []string{"aged-1", "aged-2"}
	rolledUp, err := RollupLLMCallIDs(t.Context(), database, selected)
	testutil.FailErr(t, "roll up selected receipts", err)
	if rolledUp != 2 {
		t.Fatalf("rolled up=%d want 2", rolledUp)
	}
	for _, id := range []string{"aged-1", "aged-2"} {
		if rowExists(t, database, `SELECT 1 FROM llm_calls WHERE id = ?`, id) {
			t.Fatalf("aged detail row %s was not rolled up", id)
		}
	}
	for _, id := range []string{"fresh", "unselected"} {
		if !rowExists(t, database, `SELECT 1 FROM llm_calls WHERE id = ?`, id) {
			t.Fatalf("unselected receipt %s was removed", id)
		}
	}
	day := timelayout.Format(old)[:10]
	var callCount, promptTokens, completionTokens, estimatedNanoUSD int64
	err = database.QueryRowContext(t.Context(), `
		SELECT call_count, prompt_tokens, completion_tokens, estimated_nano_usd
		FROM llm_call_rollups
		WHERE project_id = ? AND session_id = 'sess-1' AND provider_id = 'anthropic' AND model = 'claude' AND day = ?
	`, testdbseed.DefaultProjectID, day).Scan(&callCount, &promptTokens, &completionTokens, &estimatedNanoUSD)
	testutil.FailErr(t, "read llm_call_rollups", err)
	if callCount != 2 || promptTokens != 150 || completionTokens != 30 || estimatedNanoUSD != 7_000_000 {
		t.Fatalf("rollup totals = (calls=%d prompt=%d completion=%d usd=%d) want (2,150,30,7000000)",
			callCount, promptTokens, completionTokens, estimatedNanoUSD)
	}

	rolledUp, err = RollupLLMCallIDs(t.Context(), database, selected)
	testutil.FailErr(t, "repeat selected rollup", err)
	if rolledUp != 0 {
		t.Fatalf("second pass rolled up=%d want 0", rolledUp)
	}
	rolledUp, err = RollupLLMCallIDs(t.Context(), database, nil)
	testutil.FailErr(t, "roll up empty selection", err)
	if rolledUp != 0 {
		t.Fatalf("empty selection rolled up=%d want 0", rolledUp)
	}
}

func TestMaintenancePassOptimizesFTSOnAnInterval(t *testing.T) {
	database := openTestDB(t)
	cfg := DefaultRetention()
	cfg.IncrementalVacuumMinFreelistPages = 9999
	// Empty retention tables isolate the FTS maintenance latch.
	cfg.OperationJournals = 0

	report, err := RunMaintenancePass(t.Context(), database, cfg, true)
	testutil.FailErr(t, "maintenance pass", err)
	if len(report.FTSOptimized) != 2 {
		t.Fatalf("first run optimized=%v want both tables", report.FTSOptimized)
	}

	report2, err := RunMaintenancePass(t.Context(), database, cfg, true)
	testutil.FailErr(t, "maintenance pass second pass", err)
	if len(report2.FTSOptimized) != 0 {
		t.Fatalf("second pass within interval optimized=%v want none", report2.FTSOptimized)
	}
}

func insertTestSession(t *testing.T, database Handle, id string) {
	t.Helper()
	testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
}

func sessionIDExists(database DBTX, id string) (string, error) {
	var got string
	err := database.QueryRowContext(context.Background(), `SELECT id FROM sessions WHERE id = ?`, id).Scan(&got)
	return got, err
}

func openTestDB(t *testing.T) *Store {
	t.Helper()
	database, err := Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "Open", err)
	t.Cleanup(func() { _ = database.Close() })
	return database
}

func seedPromptSubmissionRow(t *testing.T, database Handle, id string, admissionSeq int64, status, at string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
INSERT INTO prompt_submissions (id, session_id, admission_seq, project_id, input_digest, input_json, status, created_at, completed_at, origin, submitted_by)
VALUES (?, 'sess-1', ?, ?, 'digest', '{}', ?, ?, ?, 'user', (SELECT id FROM people WHERE role = 'owner'))`,
		id, admissionSeq, testdbseed.DefaultProjectID, status, at, at)
	testutil.FailErr(t, "insert prompt submission", err)
}

func seedCommandInvocationRow(t *testing.T, database Handle, id, at string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
INSERT INTO command_invocations (operation_id, input_digest, response_json, created_at)
VALUES (?, 'digest', '{}', ?)`, id, at)
	testutil.FailErr(t, "insert command invocation", err)
}

func seedLLMCallRow(t *testing.T, database Handle, id, projectID, sessionID string, at time.Time) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
INSERT INTO llm_calls (id, session_id, project_id, status, started_at)
VALUES (?, ?, ?, 'reported', ?)`, id, sessionID, projectID, timelayout.Format(at))
	testutil.FailErr(t, "insert llm call", err)
}

func seedReportedLLMCallRow(t *testing.T, database Handle, id, projectID, sessionID, providerID, model string, at time.Time, promptTokens, completionTokens, estimatedNanoUSD int64) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
INSERT INTO llm_calls (
	id, session_id, project_id, provider_id, model, status,
	prompt_tokens, completion_tokens, estimated_nano_usd, started_at, completed_at
) VALUES (?, ?, ?, ?, ?, 'reported', ?, ?, ?, ?, ?)`,
		id, sessionID, projectID, providerID, model, promptTokens, completionTokens, estimatedNanoUSD,
		timelayout.Format(at), timelayout.Format(at))
	testutil.FailErr(t, "insert reported llm call", err)
}

func rowExists(t *testing.T, database DBTX, query string, args ...any) bool {
	t.Helper()
	var one int
	err := database.QueryRowContext(t.Context(), query, args...).Scan(&one)
	if IsNoRows(err) {
		return false
	}
	testutil.FailErr(t, "probe row", err)
	return true
}

// Pages another owner freed, such as the snapshot sweep, are returned even
// when retention itself deleted nothing.
func TestRetentionReturnsPagesItDidNotFree(t *testing.T) {
	database := openTestDB(t)
	ctx := t.Context()
	_, err := database.ExecContext(ctx, `CREATE TABLE freed_elsewhere (body BLOB NOT NULL)`)
	testutil.FailErr(t, "create scratch table", err)
	for range 2000 {
		_, err := database.ExecContext(ctx, `INSERT INTO freed_elsewhere (body) VALUES (zeroblob(4000))`)
		testutil.FailErr(t, "fill scratch table", err)
	}
	_, err = database.ExecContext(ctx, `DROP TABLE freed_elsewhere`)
	testutil.FailErr(t, "free scratch pages", err)
	freelist := func() int64 {
		var pages int64
		testutil.FailErr(t, "read freelist", database.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&pages))
		return pages
	}
	before := freelist()
	if before < 1500 {
		t.Fatalf("freelist = %d pages; the test cannot show a reclaim", before)
	}
	report, err := RunMaintenancePass(ctx, database, DefaultRetention(), true)
	testutil.FailErr(t, "maintenance pass", err)
	if report.TotalDeleted() != 0 || !report.IncrementalVacuumed {
		t.Fatalf("report = %+v, want a vacuum without deletions", report)
	}
	if after := freelist(); after >= DefaultRetention().IncrementalVacuumMinFreelistPages {
		t.Fatalf("freelist after maintenance = %d, was %d", after, before)
	}
}

// A single wake must reclaim more than one pass even without application writes.
func TestMaintenanceDrainsIdleFreelist(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "small-pages.db")
	writer, err := sql.Open("sqlite", fileDSN(path, writerDSNQuery))
	testutil.FailErr(t, "open fixture writer", err)
	t.Cleanup(func() { _ = writer.Close() })
	writer.SetMaxOpenConns(1)
	_, err = writer.ExecContext(ctx, `PRAGMA page_size=512; PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL`)
	testutil.FailErr(t, "configure small fixture pages", err)
	testutil.FailErr(t, "create fixture schema", prepareStoreSchema(ctx, writer, true))
	reader, err := OpenReadOnly(ctx, path)
	testutil.FailErr(t, "open fixture reader", err)
	database := newStore(writer, reader)
	t.Cleanup(func() { _ = database.Close() })
	_, err = database.ExecContext(ctx, `CREATE TABLE freed_elsewhere(body BLOB NOT NULL);
WITH RECURSIVE rows(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM rows WHERE n<3000)
INSERT INTO freed_elsewhere SELECT zeroblob(400) FROM rows;
DROP TABLE freed_elsewhere`)
	testutil.FailErr(t, "free more than one vacuum pass", err)
	var before int64
	testutil.FailErr(t, "read initial freelist", database.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&before))
	if before <= vacuumSlicePages*vacuumSlicesPerPass {
		t.Fatalf("freelist=%d, need more than one pass", before)
	}
	turns := 0
	testutil.FailErr(t, "drain one maintenance wake", drainMaintenance(ctx, database, DefaultRetention(), func(context.Context, *Store) error { turns++; return nil }))
	if turns < 2 {
		t.Fatal("multiple passes did not yield between admissions")
	}
	var remaining int64
	testutil.FailErr(t, "read drained freelist", database.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&remaining))
	if remaining >= DefaultRetention().IncrementalVacuumMinFreelistPages {
		t.Fatalf("one wake left %d of %d free pages", remaining, before)
	}
}

func TestMaintenanceWaitsForQuietWritesWithoutAbandoningItsWake(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &Store{writer: &sql.DB{}}
		done := make(chan error, 1)
		start := time.Now()
		go func() { done <- waitForMaintenanceTurn(t.Context(), store) }()
		synctest.Wait()
		time.Sleep(maintenanceQuietPeriod / 2)
		store.noteWrite()
		time.Sleep(maintenanceQuietPeriod / 2)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("maintenance admitted during writes: %v", err)
		default:
		}
		testutil.FailErr(t, "resume pending maintenance after writes quiet", <-done)
		if waited := time.Since(start); waited != maintenanceQuietPeriod*3/2 {
			t.Fatalf("maintenance waited %v after the last write's quiet period", waited)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := waitForMaintenanceTurn(ctx, store); !errors.Is(err, context.Canceled) {
			t.Fatalf("stop waiting maintenance: %v", err)
		}
	})
}
