package app

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// tableReads collects the host store tables that statements read while it is
// on. SQLite names every table a statement reads when it compiles it.
type tableReads struct {
	mu     sync.Mutex
	on     bool
	tables map[string]bool
}

func (r *tableReads) observe(t *testing.T, databasePath string) {
	t.Helper()
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
		if !strings.Contains(dsn, databasePath) {
			return nil
		}
		return conn.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, _, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite.AuthRead {
				r.mu.Lock()
				if r.on {
					r.tables[table] = true
				}
				r.mu.Unlock()
			}
			return sqlite.AuthorizerOK
		})
	})
}

func (r *tableReads) set(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.on = on; on {
		r.tables = map[string]bool{}
	}
}

// identityTables say who may read, not what a relation holds. A watch follows
// them through its route's authority.
var identityTables = []string{"sessions", "projects", "project_roots"}

// writtenOnceTables hold rows that never change and that a reader finds only
// through a row of a declared table, which is written with or after them.
var writtenOnceTables = []string{"source_text_contributions"}

// newWatchedRows builds the application with a project whose rows reach every
// watched relation. opening sees the database's path before it is opened.
func newWatchedRows(t *testing.T, opening func(*testing.T, string)) (*ServeApp, *project.Project, tools.ToolContext) {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	ctx := t.Context()
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	opening(t, cfg.DBPath)
	app, err := Build(ctx, cfg)
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })

	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	testutil.FailErr(t, "seed root", os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644))
	proj, err := project.NewSQLRegistry(app.DB).Create(ctx, project.CreateParams{Name: "watched", Roots: []project.AttachRootParams{{Path: dir, Label: "watched"}}})
	testutil.FailErr(t, "project", err)
	sess, err := sessionstore.NewSQL(app.DB).Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "session", err)
	// The first transaction after a schema change names no place.
	_, err = app.DB.ExecContext(ctx, `INSERT INTO history_pruned_bodies (class, owner_id, project_id, pruned_at, reason) VALUES ('c', 'o', ?1, '2026-12-23T10:00:00Z', 'r')`, proj.ID)
	testutil.FailErr(t, "first write", err)
	_, err = app.DB.ExecContext(ctx, `DELETE FROM watch_wake_work`)
	testutil.FailErr(t, "forget first write", err)
	seedWatchedRows(t, app, sess, proj.Roots[0].Path)

	tc, err := app.Sessions.Manager.ToolContext.Build(ctx, sess, "coordinator", inject.Machine{})
	testutil.FailErr(t, "tool context", err)
	seedSourceChange(t, app, tc)
	return app, proj, tc
}

// A change names the project it was made in, or the folder of a scan, so that
// it wakes nobody else. A row whose owner went with it names nobody.
func TestWatchedChangesNameTheirPlace(t *testing.T) {
	app, proj, _ := newWatchedRows(t, func(*testing.T, string) {})
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := app.DB.ExecContext(t.Context(), statement, args...)
		testutil.FailErr(t, "write "+statement, err)
	}
	places := func() map[string][]string {
		t.Helper()
		tx, err := app.DB.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin", err)
		rows, err := db.DrainWakeWork(t.Context(), tx, 10_000)
		testutil.FailErr(t, "drain", err)
		testutil.FailErr(t, "commit", tx.Commit())
		found := map[string][]string{}
		for _, row := range rows {
			if place := row.ProjectID + row.Folder; !slices.Contains(found[row.Table], place) {
				found[row.Table] = append(found[row.Table], place)
			}
		}
		return found
	}
	const at = "2026-12-23T11:00:00Z"
	folder := proj.Roots[0].Path
	exec(`INSERT INTO source_command_windows (id, project_id, session_id, tool_name, command_line, state, ordinal, started_ts) VALUES ('watched-window', ?1, 's', 'command', 'make', 'running', 1, ?2)`, proj.ID, at)
	exec(`INSERT INTO worker_reply_requests (worker_id, seq) VALUES ('worker-watched-job', 1)`)
	exec(`INSERT INTO worker_message_replies (worker_id, message_seq, reply_to_seq) VALUES ('worker-watched-job', 2, 1)`)
	exec(`INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at) VALUES ('watched-pass', ?1, '[]', 'manual', ?2)`, folder, at)
	exec(`INSERT INTO security_assessments (id, canonical_path, source_snapshot_id, required_scanners_json, target_kind, trigger, created_at) VALUES ('watched-assessment', ?1, 'snapshot', '[]', 'full', 'manual', ?2)`, folder, at)
	exec(`INSERT INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES ('watched-assessment', 'watched-scan', ?1)`, at)
	exec(`INSERT INTO scan_finding_events (canonical_path, scanner_id, fingerprint, event, snapshot_id, scan_id, observed_at, finding_json) VALUES (?1, 'lycaon-sast', 'finding-2', 'introduced', 'snapshot', 'watched-scan', ?2, '{}')`, folder, at)
	changed := places()
	for _, relation := range subscribableRelations() {
		for _, input := range relation.Watch.RevisionInputs {
			if input.Contract != recordrelations.WatchContractTransactional || input.Table == "history_pruned_bodies" {
				continue
			}
			if len(changed[input.Table]) == 0 {
				t.Errorf("%s: no change of it was seen", input.Table)
			}
			for _, place := range changed[input.Table] {
				if place != proj.ID && place != folder {
					t.Errorf("%s: a change in %s names %q", input.Table, proj.ID, place)
				}
			}
		}
	}

	exec(`DELETE FROM workers WHERE id = 'worker-watched-job'`)
	deleted := places()
	if !slices.Equal(deleted["workers"], []string{proj.ID}) || !slices.Equal(deleted["worker_rounds"], []string{""}) {
		t.Errorf("a deleted worker names %q and its rounds %q, want its project and nobody", deleted["workers"], deleted["worker_rounds"])
	}
}

// A watch wakes for the tables its relation declares, so a relation's reader
// may read no other host table: a change there would leave the watch showing
// rows that an ordinary query no longer returns.
func TestWatchedRelationsDeclareTheTablesTheyRead(t *testing.T) {
	var reads tableReads
	app, proj, tc := newWatchedRows(t, reads.observe)
	ctx := t.Context()
	for _, relation := range subscribableRelations() {
		readers := tc.Host.RecordReaders
		if relation.Database != recordrelations.RecordsDatabase {
			readers = tc.Host.RootRecordReaders(proj.Roots[0].ID, "")
		}
		// A schema change makes every open connection compile its cached
		// statements again.
		_, err := app.DB.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE recompile_for_%s (x)`, relation.Name))
		testutil.FailErr(t, "change schema", err)

		reads.set(true)
		rows, _, err := readers.ReadRows(ctx, relation.Name, recordrelations.Request{})
		reads.set(false)
		testutil.FailErr(t, "read "+string(relation.Name), err)

		declared, transactional := map[string]bool{}, false
		for _, input := range relation.Watch.RevisionInputs {
			declared[input.Table] = true
			transactional = transactional || input.Contract == recordrelations.WatchContractTransactional
		}
		if transactional && len(rows) == 0 {
			t.Errorf("%s: no rows; its reader did not reach everything it reads", relation.Name)
		}
		for _, table := range slices.Sorted(maps.Keys(reads.tables)) {
			if declared[table] || slices.Contains(identityTables, table) || slices.Contains(writtenOnceTables, table) || !hostTable(t, app, table) {
				continue
			}
			t.Errorf("%s reads %s and does not declare it as a revision input", relation.Name, table)
		}
	}
}

// seedSourceChange records one change that a worker's round typed into a shared
// document while a commit moved the branch, so its row draws on every ledger
// table.
func seedSourceChange(t *testing.T, app *ServeApp, tc tools.ToolContext) {
	t.Helper()
	ctx := t.Context()
	at := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	change := sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: tc.Source.ActiveRootID, Path: "a.go"},
		ProjectID:      tc.Identity.ProjectID, BranchID: tc.Source.ProjectSourceBranch, Op: wire.SourceChangeOpWrite,
		Origin: wire.SourceChangeOriginAgent, SessionID: tc.Identity.SessionID,
		After: []byte("package a\n"),
	}
	testutil.FailErr(t, "record the file", tc.Source.SourceLedger.Record(ctx, change))
	file, err := db.New(app.DB).GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: change.ProjectID, BranchID: change.BranchID.String(), RootID: change.RootID, Path: change.Path,
	})
	testutil.FailErr(t, "find the file", err)

	tx, err := app.DB.BeginTx(ctx, nil)
	testutil.FailErr(t, "begin typing", err)
	defer func() { _ = tx.Rollback() }()
	testutil.FailErr(t, "type", sourceledger.RecordTextContributionTx(ctx, tx, sourceledger.TextContribution{
		ProjectID: change.ProjectID, FileID: file.FileID, DocumentID: "watched-document", Epoch: 1, Revision: 2,
		OperationID: "watched-typing", Origin: change.Origin, SessionID: change.SessionID, JobID: "watched-job",
		Inserted: []sourceledger.TextIdentityRange{{Client: 2, End: 11}}, CreatedAt: at,
	}))
	_, err = tx.ExecContext(ctx, `INSERT INTO source_git_transitions (id, branch_id, project_id, root_id, kind, ordinal, observed_ts)
		VALUES ('watched-commit', ?1, ?2, ?3, 'commit', 1, ?4)`, change.BranchID.String(), change.ProjectID, change.RootID, at.Format(time.RFC3339))
	testutil.FailErr(t, "seed commit", err)
	testutil.FailErr(t, "commit typing", tx.Commit())

	change.JobID, change.GitTransitionID = "watched-job", "watched-commit"
	change.Before, change.After = change.After, []byte("package a // changed\n")
	change.TextBefore = &sourceledger.TextState{DocumentID: "watched-document", Epoch: 1, Revision: 1, Spans: []sourceledger.TextSpan{{Client: 1, Length: 10}}}
	change.TextAfter = &sourceledger.TextState{DocumentID: "watched-document", Epoch: 1, Revision: 2, Spans: []sourceledger.TextSpan{
		{Client: 1, Length: 9}, {Client: 2, Index: 9, Length: 11}, {Client: 1, Index: 20, Clock: 9, Length: 1},
	}}
	testutil.FailErr(t, "record change", tc.Source.SourceLedger.Record(ctx, change))
}

func hostTable(t *testing.T, app *ServeApp, name string) bool {
	t.Helper()
	var n int
	testutil.FailErr(t, "schema", app.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = ?1 AND name NOT LIKE 'sqlite_%'`, name).Scan(&n))
	return n == 1
}

// seedWatchedRows gives the session a worker that finished a round with
// changes and is asking in the next, a completed scan with a finding, a shared
// finding and a review run.
func seedWatchedRows(t *testing.T, app *ServeApp, sess *wire.Session, root string) {
	t.Helper()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := app.DB.ExecContext(t.Context(), statement, args...)
		testutil.FailErr(t, "seed "+statement, err)
	}
	const at = "2026-12-23T10:00:00Z"
	testdbseed.InsertChildSession(t, app.DB, "watched-child", sess.ID)
	exec(`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at, completed_at, result_json, merge_status)
		VALUES ('watched-job', ?1, ?2, 'watched-child', 'implementer', 'complete', '', '', ?3, ?3, '{"status":"complete"}', 'pending')`, sess.ProjectID, sess.ID, at)
	testdbseed.InsertWorkerRound(t, app.DB, "watched-job")
	exec(`UPDATE workers SET child_session_id = 'watched-child', next_message_seq = 3, next_round_ordinal = 3`)
	exec(`UPDATE worker_rounds SET settled_at = ?1, checkpoint_id = 'watched-checkpoint'`, at)
	exec(`INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES ('watched-result', 'watched-job', 'complete', '{"status":"complete"}', ?1)`, at)

	exec(`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('watched-next', ?1, ?2, 'watched-child', 'implementer', 'waiting', '', '', ?3)`, sess.ProjectID, sess.ID, at)
	exec(`INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, brief)
		VALUES ('worker-watched-job', 2, 'watched-next', 'local', 'round-watched-next', ?1, 'work')`, at)
	exec(`INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at) VALUES ('watched-child', 'watched-next', '{"decision_id":"d-1","question":"which?"}', ?1)`, at)
	for seq, role := range []string{"coordinator", "worker"} {
		exec(`INSERT INTO worker_messages (id, worker_id, seq, sender_role, sender_id, recipient_role, round_ordinal, body, needs_reply, operation_id, created_at)
			VALUES ('watched-message-' || ?1, 'worker-watched-job', ?1, ?2, 'sender', ?3, 2, 'text', 0, 'message-' || ?1, ?4)`,
			seq+1, role, map[string]string{"coordinator": "worker", "worker": "coordinator"}[role], at)
	}
	exec(`INSERT INTO findings (session_id, agent, summary, ref, created_at) VALUES (?1, 'explorer', 'shared', 'a.go', ?2)`, sess.ID, at)

	testdbseed.InsertSessionWorkflowRun(t, app.DB, "watched-run", sess.ID, "running")
	exec(`INSERT INTO workflow_review_subjects (id, run_id, phase, revision, subject_json) VALUES ('watched-subject', 'watched-run', 'test-phase', 'revision', '{}')`)
	exec(`INSERT INTO workflow_review_assignments (id, run_id, subject_id, phase, work_id, agent, binding_json)
		VALUES ('watched-assignment', 'watched-run', 'watched-subject', 'test-phase', 'review/skeptic', 'skeptic', '{"id":"watched-assignment","run_id":"watched-run","phase":"test-phase","work_id":"review/skeptic","agent":"skeptic"}')`)

	scans := scan.NewSQLStore(app.DB)
	testutil.FailErr(t, "request scan", scans.Runs.Insert(t.Context(), wire.CodeScan{
		ID: "watched-scan", SessionID: sess.ID, CanonicalPath: root, ScannerID: "lycaon-sast", Trigger: wire.ScanTriggerManual,
		Categories: []wire.ScanCategory{wire.ScanCategorySecurity}, Status: wire.CodeScanStatusPending, CreatedAt: time.Now().UTC(),
	}, nil, ""))
	claimed, err := scans.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	_, err = scans.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{FindingsCount: 1, Findings: []wire.SecurityFinding{{
		RuleID: "rule-1", Level: wire.FindingLevelHigh, Message: "Unchecked input",
		Fingerprints: wire.SecurityFindingFingerprints{Primary: "finding-1"},
	}}})
	testutil.FailErr(t, "complete scan", err)
}
