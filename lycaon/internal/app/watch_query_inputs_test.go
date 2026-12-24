package app

import (
	"database/sql"
	"errors"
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
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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

// A watch wakes for the tables its relation declares, so a relation's reader
// may read no other host table: a change there would leave the watch showing
// rows that an ordinary query no longer returns.
func TestWatchedRelationsDeclareTheTablesTheyRead(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	ctx := t.Context()
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	var reads tableReads
	reads.observe(t, cfg.DBPath)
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
	seedWatchedRows(t, app, sess, proj.Roots[0].Path)

	tc, err := app.Sessions.Manager.ToolContext.Build(ctx, sess, "coordinator", inject.Machine{})
	testutil.FailErr(t, "tool context", err)
	testutil.FailErr(t, "bind records", tc.Host.BindRecords(ctx, &tc))
	var unread []recordrelations.Name
	for _, relation := range watchedSources(t) {
		readers := tc.Host.RecordReaders
		if relation.Database != recordrelations.RecordsDatabase {
			readers = tc.Host.RootRecordReaders(proj.Roots[0].ID, "")
		}
		// A schema change makes every open connection compile its cached
		// statements again.
		_, err := app.DB.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE recompile_for_%s (x)`, strings.ReplaceAll(relation.String(), "/", "_")))
		testutil.FailErr(t, "change schema", err)

		request := recordrelations.Request{}
		if own := len(relation.spec.Kinds[relation.kind].RevisionInputs) > 0; own {
			request.Equal = map[string]any{"kind": relation.kind}
		}
		reads.set(true)
		rows, _, err := readers.ReadRows(ctx, relation.Name, request)
		reads.set(false)
		if errors.Is(err, recordrelations.ErrNoReader) {
			unread = append(unread, relation.Name)
			continue
		}
		testutil.FailErr(t, "read "+relation.String(), err)

		declared, transactional := map[string]bool{}, false
		for _, input := range relation.inputs {
			declared[input.Table] = true
			transactional = transactional || input.Contract == sqlshape.ContractTransactional
		}
		if transactional && len(rows) == 0 {
			t.Errorf("%s: no rows; its reader did not reach everything it reads", relation)
		}
		for _, table := range slices.Sorted(maps.Keys(reads.tables)) {
			if declared[table] || slices.Contains(identityTables, table) || !hostTable(t, app, table) {
				continue
			}
			t.Errorf("%s reads %s and does not declare it as a revision input", relation, table)
		}
	}
	if noReaderYet := []recordrelations.Name{recordrelations.CommandResults, recordrelations.EndpointReadiness}; !slices.Equal(unread, noReaderYet) {
		t.Errorf("relations without a reader: %v, want %v", unread, noReaderYet)
	}
}

// questions writes to the question ledgers.
func questions(t *testing.T, store *db.Store, write func(*sql.Tx) error) {
	t.Helper()
	tx, err := store.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin", err)
	defer func() { _ = tx.Rollback() }()
	testutil.FailErr(t, "write ledger", write(tx))
	testutil.FailErr(t, "commit", tx.Commit())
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
	store, ok := app.DB.(*db.Store)
	if !ok {
		t.Fatalf("app database is %T", app.DB)
	}
	testdbseed.InsertChildSession(t, app.DB, "watched-child", sess.ID)
	testdbseed.InsertWorkerJob(t, app.DB, "watched-job", "watched-child")
	exec(`UPDATE worker_jobs SET project_id = ?1, parent_session_id = ?2, status = 'complete', completed_at = ?3, result_json = '{"status":"complete"}', merge_status = 'pending' WHERE id = 'watched-job'`, sess.ProjectID, sess.ID, at)
	testdbseed.InsertWorkerRound(t, app.DB, "watched-job")
	exec(`UPDATE workers SET child_session_id = 'watched-child', next_message_seq = 3, next_round_ordinal = 3`)
	exec(`UPDATE worker_rounds SET settled_at = ?1, checkpoint_id = 'watched-checkpoint'`, at)
	exec(`INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES ('watched-result', 'watched-job', 'complete', '{"status":"complete"}', ?1)`, at)

	exec(`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('watched-next', ?1, ?2, 'watched-child', 'implementer', 'waiting', '', '', ?3)`, sess.ProjectID, sess.ID, at)
	exec(`INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, brief)
		VALUES ('worker-watched-job', 2, 'watched-next', 'local', 'round-watched-next', ?1, 'work')`, at)
	exec(`INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at) VALUES ('watched-child', 'watched-next', '{"decision_id":"d-1","question":"which?"}', ?1)`, at)
	questions(t, store, func(tx *sql.Tx) error {
		_, err := questionledgers.RecordDecisionOpenedTx(t.Context(), tx, questionledgers.DecisionOpenInput{
			DecisionID: "d-1", ParentSessionID: sess.ID, ChildSessionID: "watched-child", JobID: "watched-next", Question: "which?", Round: 2,
		})
		return err
	})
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
