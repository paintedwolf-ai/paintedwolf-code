package watchqueries_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/app"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configdir"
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
	"github.com/lycaon/lycaon/internal/tools/recordaccess"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// tableReads collects the host store tables that the test's own statements read
// while it is on. SQLite names every table a statement reads when it compiles
// it, on the goroutine that asked; the host's other work compiles on its own.
type tableReads struct {
	mu     sync.Mutex
	on     bool
	tables map[string]bool
}

func (r *tableReads) observe(t *testing.T, databasePath string) {
	t.Helper()
	driver, err := db.SQLiteDriver()
	testutil.FailErr(t, "store driver", err)
	driver.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, dsn string) error {
		if !strings.Contains(dsn, databasePath) {
			return nil
		}
		return conn.(sqlite.AuthorizerRegisterer).RegisterAuthorizer(func(action sqlite.AuthorizerActionCode, table, _, _, _ string) sqlite.AuthorizerReturnCode {
			if action == sqlite.AuthRead && calledByThisTest() {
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

func calledByThisTest() bool {
	pcs := make([]uintptr, 256)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	for {
		frame, more := frames.Next()
		if strings.HasSuffix(frame.Function, ".TestWatchedRelationsDeclareTheTablesTheyRead") {
			return true
		}
		if !more {
			return false
		}
	}
}

func (r *tableReads) set(on bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.on = on; on {
		r.tables = map[string]bool{}
	}
}

// identityTables say who may read, in which mode, and what a session is called,
// not what a relation holds. A watch follows them through its route's authority.
var identityTables = []string{"sessions", "projects", "project_roots"}

// openingMessages is read only for the message that opened a turn. That message
// is there before the turn, whose own table is declared.
const openingMessages = "messages"

func subscribableRelations() []recordrelations.Relation {
	return slices.DeleteFunc(recordrelations.All(), func(relation recordrelations.Relation) bool {
		return relation.Watch == nil || relation.Watch.UnwatchableReason != ""
	})
}

// A watch wakes for the tables its relation, or the kinds that it asks for,
// declare. So the reader may read no other host table: a change there would
// leave the watch showing rows that an ordinary query no longer returns. A
// declared table that does not exist never wakes a watch.
func TestWatchedRelationsDeclareTheTablesTheyRead(t *testing.T) {
	var reads tableReads
	host, proj, tc := newWatchedApp(t, &reads)
	ctx := t.Context()
	var unread []recordrelations.Name
	for _, relation := range subscribableRelations() {
		readers := tc.Host.RecordReaders
		if relation.Database != recordrelations.RecordsDatabase {
			readers = tc.Host.RootRecordReaders(proj.Roots[0].ID, "")
		}
		parts := []recordrelations.WatchKindEntry{{}}
		if len(relation.Watch.Kinds) > 0 {
			parts = relation.Watch.Kinds
		}
		for _, part := range parts {
			name, request := string(relation.Name), recordrelations.Request{}
			if part.Kind != "" {
				name += " of kind " + part.Kind
				request.Equal = map[string]any{"kind": part.Kind}
			}
			declared, transactional := map[string]bool{}, false
			for _, input := range slices.Concat(relation.Watch.RevisionInputs, part.RevisionInputs) {
				declared[input.Table] = true
				if input.Contract == recordrelations.WatchContractTransactional {
					transactional = true
					if !hostTable(t, host, input.Table) {
						t.Errorf("%s declares %s, which is no table", name, input.Table)
					}
				}
			}
			// A schema change makes every open connection compile its cached
			// statements again.
			_, err := host.DB.ExecContext(ctx, fmt.Sprintf(`CREATE TABLE "recompile for %s" (x)`, name))
			testutil.FailErr(t, "change schema", err)

			reads.set(true)
			rows, _, err := readers.ReadRows(ctx, relation.Name, request)
			reads.set(false)
			if errors.Is(err, recordrelations.ErrNoReader) {
				unread = append(unread, relation.Name)
				break
			}
			testutil.FailErr(t, "read "+name, err)
			if !transactional {
				// The store's own events announce its changes.
				continue
			}
			if len(reads.tables) == 0 {
				t.Errorf("%s: its reader compiled no statement here", name)
			}
			if len(rows) == 0 {
				t.Errorf("%s: no rows; its reader did not reach everything it reads", name)
			}
			for _, table := range slices.Sorted(maps.Keys(reads.tables)) {
				if declared[table] || slices.Contains(identityTables, table) || table == openingMessages || !hostTable(t, host, table) {
					continue
				}
				t.Errorf("%s reads %s and does not declare it as a revision input", name, table)
			}
		}
	}
	if noReaderYet := []recordrelations.Name{recordrelations.CommandResults}; !slices.Equal(unread, noReaderYet) {
		t.Errorf("relations without a reader: %v, want %v", unread, noReaderYet)
	}
}

// newWatchedApp builds the host with a session that has rows in every relation
// of the host store, and returns the session's tools.
func newWatchedApp(t *testing.T, reads *tableReads) (*app.ServeApp, *project.Project, tools.ToolContext) {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	ctx := t.Context()
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	cfg := configuration.Config{DBPath: filepath.Join(t.TempDir(), "host.db"), ListenAddr: "127.0.0.1:0", ConfigRoot: configlayout.FindModuleRoot()}
	reads.observe(t, cfg.DBPath)
	host, err := app.Build(ctx, cfg)
	testutil.FailErr(t, "build host", err)
	t.Cleanup(func() { _ = host.Close() })

	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "root", err)
	testutil.FailErr(t, "seed root", os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644))
	proj, err := project.NewSQLRegistry(host.DB).Create(ctx, project.CreateParams{Name: "watched", Roots: []project.AttachRootParams{{Path: dir, Label: "watched"}}})
	testutil.FailErr(t, "project", err)
	sess, err := sessionstore.NewSQL(host.DB).Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "session", err)
	seedWatchedRows(t, host, sess, proj.Roots[0].Path)

	tc, err := host.Sessions.Manager.ToolContext.Build(ctx, sess, "coordinator", inject.Machine{})
	testutil.FailErr(t, "tool context", err)
	testutil.FailErr(t, "bind records", tc.Host.BindRecords(ctx, &tc))
	reach := recordrelations.Reach{Topology: recordaccess.Topology(tc)}
	tc.Host.BindRecordReadersForReach(tc, &reach, tc.Host.RecordReaders)
	seedSourceChange(t, host, tc)
	return host, proj, tc
}

// A look at the host's records reads one state of them. So a reader of such a
// relation sees none of what is written after that state was opened, here the
// loss of everything that the relations hold.
func TestWatchedHostRecordsAreReadFromOneState(t *testing.T) {
	var reads tableReads
	host, proj, tc := newWatchedApp(t, &reads)
	var relations []recordrelations.Relation
	tables := map[string]bool{}
	for _, relation := range subscribableRelations() {
		if slices.ContainsFunc(relation.Watch.RevisionInputs, func(input recordrelations.WatchRevisionInput) bool {
			return input.Contract != recordrelations.WatchContractTransactional
		}) {
			continue
		}
		relations = append(relations, relation)
		for _, input := range relation.Watch.RevisionInputs {
			tables[input.Table] = true
		}
	}
	read := func(ctx context.Context, relation recordrelations.Relation) any {
		t.Helper()
		readers := tc.Host.RecordReaders
		if relation.Database != recordrelations.RecordsDatabase {
			readers = tc.Host.RootRecordReaders(proj.Roots[0].ID, "")
		}
		rows, _, err := readers.ReadRows(ctx, relation.Name, recordrelations.Request{})
		testutil.FailErr(t, "read "+string(relation.Name), err)
		return rows
	}
	state, scope := db.WithReadScope(t.Context())
	defer scope.Close()
	before := map[recordrelations.Name]any{}
	for _, relation := range relations {
		before[relation.Name] = read(state, relation)
	}
	loseTables(t, host, tables)
	for _, relation := range relations {
		if now := read(t.Context(), relation); reflect.DeepEqual(now, before[relation.Name]) {
			t.Errorf("%s: still %+v, so a read of the later state would not show", relation.Name, now)
		}
		if after := read(state, relation); !reflect.DeepEqual(after, before[relation.Name]) {
			t.Errorf("%s: read %+v from the state that held %+v", relation.Name, after, before[relation.Name])
		}
	}
}

// loseTables empties the tables, whatever refers to them or guards them.
func loseTables(t *testing.T, host *app.ServeApp, tables map[string]bool) {
	t.Helper()
	ctx := t.Context()
	rows, err := host.DB.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type = 'trigger'`)
	testutil.FailErr(t, "list triggers", err)
	statements := []string{`PRAGMA foreign_keys = OFF`}
	for rows.Next() {
		var name string
		testutil.FailErr(t, "read a trigger", rows.Scan(&name))
		statements = append(statements, `DROP TRIGGER "`+name+`"`)
	}
	testutil.FailErr(t, "read triggers", errors.Join(rows.Err(), rows.Close()))
	for table := range tables {
		statements = append(statements, `DELETE FROM "`+table+`"`)
	}
	for _, statement := range statements {
		_, err := host.DB.ExecContext(ctx, statement)
		testutil.FailErr(t, statement, err)
	}
}

func hostTable(t *testing.T, host *app.ServeApp, name string) bool {
	t.Helper()
	var n int
	testutil.FailErr(t, "schema", host.DB.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = ?1 AND name NOT LIKE 'sqlite_%'`, name).Scan(&n))
	return n == 1
}

// seedWatchedRows gives the session a worker that finished a round with
// changes and is asking in the next, a completed scan with a finding, a shared
// finding and a review run.
func seedWatchedRows(t *testing.T, host *app.ServeApp, sess *wire.Session, root string) {
	t.Helper()
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := host.DB.ExecContext(t.Context(), statement, args...)
		testutil.FailErr(t, "seed "+statement, err)
	}
	const at = "2026-12-23T10:00:00Z"
	testdbseed.InsertChildSession(t, host.DB, "watched-child", sess.ID)
	testdbseed.InsertWorkerJob(t, host.DB, "watched-job", "watched-child")
	exec(`UPDATE worker_jobs SET project_id = ?1, parent_session_id = ?2, status = 'complete', completed_at = ?3, result_json = '{"status":"complete"}', merge_status = 'pending' WHERE id = 'watched-job'`, sess.ProjectID, sess.ID, at)
	testdbseed.InsertWorkerRound(t, host.DB, "watched-job")
	exec(`UPDATE workers SET child_session_id = 'watched-child', next_message_seq = 3, next_round_ordinal = 3`)
	exec(`UPDATE worker_rounds SET settled_at = ?1, checkpoint_id = 'watched-checkpoint'`, at)
	exec(`INSERT INTO worker_results (id, worker_job_id, status, result_json, created_at) VALUES ('watched-result', 'watched-job', 'complete', '{"status":"complete"}', ?1)`, at)

	exec(`INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('watched-next', ?1, ?2, 'watched-child', 'implementer', 'waiting', '', '', ?3)`, sess.ProjectID, sess.ID, at)
	exec(`INSERT INTO worker_rounds (worker_id, ordinal, job_id, execution_target, operation_id, created_at, brief)
		VALUES ('worker-watched-job', 2, 'watched-next', 'local', 'round-watched-next', ?1, 'work')`, at)
	exec(`INSERT INTO worker_decisions (child_session_id, job_id, decision_json, created_at) VALUES ('watched-child', 'watched-next', '{"decision_id":"d-1","worker_id":"watched-next","child_session_id":"watched-child","question":"which?"}', ?1)`, at)
	exec(`INSERT INTO worker_decision_log (decision_id, transition, parent_session_id, child_session_id, job_id, question, created_at)
		VALUES ('d-1', 'opened', ?1, 'watched-child', 'watched-next', 'which?', ?2)`, sess.ID, at)
	for seq, role := range []string{"coordinator", "worker"} {
		exec(`INSERT INTO worker_messages (id, worker_id, seq, sender_role, sender_id, recipient_role, kind, round_ordinal, body, needs_reply, operation_id, created_at)
			VALUES ('watched-message-' || ?1, 'worker-watched-job', ?1, ?2, 'sender', ?3, CASE ?2 WHEN 'coordinator' THEN 'instruction' ELSE 'note' END, 2, 'text', 0, 'message-' || ?1, ?4)`,
			seq+1, role, map[string]string{"coordinator": "worker", "worker": "coordinator"}[role], at)
	}
	exec(`INSERT INTO process_runs (handle, attempt, session_id, incarnation, mode, backgrounded, command, started_at, ended_at, outcome, sub_state, exit_code)
		VALUES ('watched-command', 1, ?1, 'earlier', 'background', 1, 'make', ?2, ?2, 'succeeded', 'exited', 0)`, sess.ID, at)
	exec(`INSERT INTO scan_requests (id, session_id, categories_json, start_json, state, created_at)
		VALUES ('watched-scan-req', ?1, '["security"]', '{}', 'requested', ?2)`, sess.ID, at)
	exec(`INSERT INTO findings (session_id, agent, summary, ref, created_at) VALUES (?1, 'explorer', 'shared', 'a.go', ?2)`, sess.ID, at)

	testdbseed.InsertSessionWorkflowRun(t, host.DB, "watched-run", sess.ID, "running")
	workflow, phase := reviewedPhase(t)
	exec(`UPDATE workflow_runs SET workflow_id = ?1, workflow_version = ?2, current_phase = ?3 WHERE id = 'watched-run'`, workflow.ID, workflow.Version, phase)
	exec(`INSERT INTO workflow_review_subjects (id, run_id, phase, revision, subject_json) VALUES ('watched-subject', 'watched-run', ?1, 'revision', '{}')`, phase)
	exec(`INSERT INTO workflow_review_assignments (id, run_id, subject_id, phase, work_id, agent, binding_json)
		VALUES ('watched-assignment', 'watched-run', 'watched-subject', ?1, 'review/skeptic', 'skeptic', json_object('id', 'watched-assignment', 'run_id', 'watched-run', 'phase', ?1, 'work_id', 'review/skeptic', 'agent', 'skeptic'))`, phase)

	scans := scan.NewSQLStore(host.DB)
	testutil.FailErr(t, "request scan", scans.Runs.Insert(t.Context(), wire.CodeScan{
		ID: "watched-scan", SessionID: sess.ID, CanonicalPath: root, ScannerID: "lycaon-sast", Trigger: wire.ScanTriggerManual,
		Categories: []wire.ScanCategory{wire.ScanCategorySecurity}, Status: wire.CodeScanStatusPending, CreatedAt: time.Now().UTC(),
	}, nil, ""))
	claimed, err := scans.Runs.ClaimNext(t.Context())
	testutil.FailErr(t, "claim scan", err)
	_, err = scans.Runs.MarkComplete(t.Context(), claimed, &scanoutput.Result{FindingsCount: 1, Warnings: []wire.ScanWarning{{
		Kind: wire.ScanWarningFilePartialParse, File: "a.go", Message: "Unreadable part",
	}}, Findings: []wire.SecurityFinding{{
		RuleID: "rule-1", Level: wire.FindingLevelHigh, Message: "Unchecked input",
		Fingerprints: wire.SecurityFindingFingerprints{Primary: "finding-1"},
	}}})
	testutil.FailErr(t, "complete scan", err)
}

// reviewedPhase returns a shipped workflow and its first phase with a review.
func reviewedPhase(t *testing.T) (workflowdef.Manifest, string) {
	t.Helper()
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load workflows", err)
	for _, workflow := range registry.List() {
		for _, phase := range workflow.PhaseDefs {
			if phase.ReviewLoop != nil {
				return workflow, phase.ID
			}
		}
	}
	t.Fatal("no shipped workflow reviews")
	return workflowdef.Manifest{}, ""
}

// placeless are the tables whose changes reach every project.
var placeless = []string{"history_pruned_bodies", "event_log", "event_log_state", "event_log_visible_seq", "event_log_visibility_epochs"}

func TestWatchedChangesNameTheirPlace(t *testing.T) {
	host, proj, _ := newWatchedApp(t, &tableReads{})
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := host.DB.ExecContext(t.Context(), statement, args...)
		testutil.FailErr(t, "write "+statement, err)
	}
	places := func() map[string][]string {
		t.Helper()
		tx, err := host.DB.BeginTx(t.Context(), nil)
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
	// The first write of a connection reaches everybody, and the seeds write to
	// another project too.
	places()
	var inputs []string
	for _, relation := range subscribableRelations() {
		for _, input := range relation.Watch.RevisionInputs {
			if input.Contract == recordrelations.WatchContractTransactional && !slices.Contains(placeless, input.Table) && !slices.Contains(inputs, input.Table) {
				inputs = append(inputs, input.Table)
			}
		}
	}
	for _, table := range inputs {
		var statement string
		switch table {
		case "worker_messages":
			// A sent message never changes.
			continue
		case "worker_rounds":
			statement = `UPDATE worker_rounds SET brief = brief WHERE settled_at IS NULL`
		case "workers":
			statement = `UPDATE workers SET updated_at = updated_at`
		default:
			var column string
			testutil.FailErr(t, "find a column of "+table, host.DB.QueryRowContext(t.Context(), `SELECT name FROM pragma_table_info(?1) WHERE cid = 0`, table).Scan(&column))
			statement = fmt.Sprintf(`UPDATE %q SET %q = %q`, table, column, column)
		}
		exec(statement)
	}
	exec(`INSERT INTO worker_messages (id, worker_id, seq, sender_role, sender_id, recipient_role, kind, round_ordinal, body, needs_reply, operation_id, created_at)
		VALUES ('watched-message-3', 'worker-watched-job', 3, 'coordinator', 'sender', 'worker', 'instruction', 2, 'text', 0, 'message-3', ?1)`, at)
	exec(`INSERT INTO worker_result_dispositions (result_id, worker_id) VALUES ('watched-result', 'worker-watched-job')`)
	exec(`INSERT INTO worker_round_openings (worker_id, round, seq) VALUES ('worker-watched-job', 2, 1)`)
	exec(`INSERT INTO worker_message_reads (worker_id, seq, reader_session_id, read_at, source) VALUES ('worker-watched-job', 1, 'watched-child', ?1, 'presented')`, at)
	exec(`INSERT INTO worker_message_blocks (worker_id, seq, reader_session_id, reason, at) VALUES ('worker-watched-job', 1, 'watched-child', 'screened', ?1)`, at)
	exec(`INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('watched-next', 'watched-job')`)
	exec(`INSERT INTO worker_workspace_preparations (worker_id, generation, binding_generation, operation_id, created_at) VALUES ('worker-watched-job', 1, 0, 'prepare', ?1)`, at)
	exec(`INSERT INTO worker_stops (worker_job_id, id, requested_by, message_seq, requested_at) VALUES ('watched-next', 'stop', 'person', 0, ?1)`, at)
	exec(`INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('watched-landing', 'watched-job', ?1, ?2)`, folder, at)
	exec(`INSERT INTO wait_leases (id, session_id, project_id, tool_call_id, profile_id, status, until_complete, conditions_json, created_at, updated_at)
		VALUES ('watched-wait', 'watched-child', ?1, 'call', 'implementer', 'armed', 1, '[]', ?2, ?2)`, proj.ID, at)
	exec(`INSERT INTO checkpoints (id, session_id, project_id, kind, status, created_at) VALUES ('watched-approval', 'watched-child', ?1, 'tool_approval', 'pending', ?2)`, proj.ID, at)
	exec(`INSERT INTO session_source_turns (session_id, opening_message_id, turn) VALUES ('watched-child', 'watched-opening', 1)`)
	exec(`INSERT INTO session_workflows (session_id, workflow_id, version, manifest_yaml, created_at, created_by) VALUES ('watched-child', 'watched', '1', 'id: watched', ?1, 'coordinator')`, at)
	exec(`INSERT INTO workflow_run_manifests (run_id, manifest_yaml) VALUES ('watched-run', 'id: watched')`)
	exec(`INSERT INTO workflow_scan_bindings (workflow_run_id, scan_id, created_at) VALUES ('watched-run', 'watched-scan', ?1)`, at)
	exec(`INSERT INTO project_promotions (project_id, root_id, source_path, destination_path, stage_path, reservation_path, phase, created_at, updated_at)
		VALUES (?1, ?2, 'from', 'to', 'stage', 'reserved', 'queued', ?3, ?3)`, proj.ID, proj.Roots[0].ID, at)
	exec(`INSERT INTO source_command_windows (id, project_id, session_id, tool_name, command_line, state, ordinal, started_ts) VALUES ('watched-window', ?1, 's', 'command', 'make', 'running', 1, ?2)`, proj.ID, at)
	exec(`INSERT INTO worker_reply_requests (worker_id, seq) VALUES ('worker-watched-job', 1)`)
	exec(`INSERT INTO worker_message_replies (worker_id, message_seq, reply_to_seq) VALUES ('worker-watched-job', 2, 1)`)
	exec(`INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at) VALUES ('watched-pass', ?1, '[]', 'manual', ?2)`, folder, at)
	exec(`INSERT INTO security_assessments (id, canonical_path, source_snapshot_id, required_scanners_json, target_kind, trigger, created_at) VALUES ('watched-assessment', ?1, 'snapshot', '[]', 'full', 'manual', ?2)`, folder, at)
	exec(`INSERT INTO assessment_scan_bindings (assessment_id, scan_id, created_at) VALUES ('watched-assessment', 'watched-scan', ?1)`, at)
	exec(`INSERT INTO scan_finding_events (canonical_path, scanner_id, fingerprint, event, snapshot_id, scan_id, observed_at, finding_json) VALUES (?1, 'lycaon-sast', 'finding-2', 'introduced', 'snapshot', 'watched-scan', ?2, '{}')`, folder, at)
	changed := places()
	for _, table := range inputs {
		if len(changed[table]) == 0 {
			t.Errorf("%s: no change of it was seen", table)
		}
		for _, place := range changed[table] {
			if place != proj.ID && place != folder {
				t.Errorf("%s: a change in %s names %q", table, proj.ID, place)
			}
		}
	}

	exec(`DELETE FROM workers WHERE id = 'worker-watched-job'`)
	deleted := places()
	if !slices.Equal(deleted["workers"], []string{proj.ID}) || !slices.Equal(deleted["worker_rounds"], []string{""}) {
		t.Errorf("a deleted worker names %q and its rounds %q, want its project and nobody", deleted["workers"], deleted["worker_rounds"])
	}
}

func seedSourceChange(t *testing.T, host *app.ServeApp, tc tools.ToolContext) {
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
	file, err := db.New(host.DB).GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: change.ProjectID, BranchID: change.BranchID.String(), RootID: change.RootID, Path: change.Path,
	})
	testutil.FailErr(t, "find the file", err)

	tx, err := host.DB.BeginTx(ctx, nil)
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
