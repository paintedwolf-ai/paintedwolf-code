package blueprints_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowblueprintfiles "github.com/lycaon/lycaon/internal/workflow/blueprintfiles"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

const movedTitle = "Workspace layout"

// planMove is a plan with one record of each kind, and what its store said
// before any move.
type planMove struct {
	mgr         *workflow.RunManager
	database    db.Handle
	plans       *blueprint.Manager
	dir         string
	from, to    string
	content     string
	before      map[string]int
	beforeAtNew map[string]int
}

func newPlanMove(t *testing.T) *planMove {
	t.Helper()
	mgr, repositories, plans, dir := testManager(t)
	plan, err := plans.Create(t.Context(), testdbseed.DefaultProjectID, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "create plan", err)
	m := &planMove{
		mgr: mgr, database: repositories.DB(), plans: plans, dir: dir,
		from: plan.Path, to: blueprint.ConventionPath("workspace-layout.md"), content: plan.Content,
	}
	seedRecordsOfPlan(t, repositories, m.from)
	// A finished run and the grant of a deleted plan still name the new path.
	grant(t, m.database, m.to, "revoked")
	testdbseed.InsertSessionWorkflowRun(t, m.database, "earlier", "sess-1", string(api.WorkflowRunStatusComplete))
	_, err = m.database.ExecContext(t.Context(), `UPDATE workflow_runs SET blueprint_path = ? WHERE id = 'earlier'`, m.to)
	testutil.FailErr(t, "bind the earlier run", err)
	m.before, m.beforeAtNew = recordsNaming(t, m.database, m.from), recordsNaming(t, m.database, m.to)
	if tables, want := slices.Sorted(maps.Keys(m.before)), []string{"blueprint_approvals", "messages", "session_workflow_scaffold", "workers", "workflow_runs"}; !slices.Equal(tables, want) {
		t.Fatalf("fixture names the plan in %v, want %v", tables, want)
	}
	return m
}

func (m *planMove) retarget(ctx context.Context) (string, error) {
	return m.plans.RetargetToTitle(ctx, testdbseed.DefaultProjectID, m.from, movedTitle)
}

// restart leaves nothing of the stopped program but its files and its store.
func (m *planMove) restart() {
	m.plans = blueprint.NewManager(blueprinttest.NewFileStore(m.dir))
	m.plans.Moves = m.mgr.Blueprints
	m.mgr.Blueprints.Creator = blueprint.WorkflowBlueprintCreator{Manager: m.plans}
	m.mgr.Blueprints.Getter = m.plans
}

func (m *planMove) write(t *testing.T, path, content string) {
	t.Helper()
	name := filepath.Join(m.dir, filepath.FromSlash(path))
	testutil.FailErr(t, "remove "+path, os.RemoveAll(name))
	testutil.FailErr(t, "write "+path, os.WriteFile(name, []byte(content), 0o600))
}

func (m *planMove) requireFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(m.dir, filepath.FromSlash(path)))
	testutil.FailErr(t, "read "+path, err)
	if string(got) != want {
		t.Fatalf("%s holds %q, want %q", path, got, want)
	}
}

func (m *planMove) requireRecords(t *testing.T, path string) {
	t.Helper()
	atOld, atNew := m.before, m.beforeAtNew
	if path == m.to {
		atOld, atNew = map[string]int{}, maps.Clone(m.before)
		// The plan's grant replaces the revoked one; the earlier run stays.
		atNew["workflow_runs"]++
	}
	if got := recordsNaming(t, m.database, m.from); !maps.Equal(got, atOld) {
		t.Fatalf("records at the old path = %v, want %v", got, atOld)
	}
	if got := recordsNaming(t, m.database, m.to); !maps.Equal(got, atNew) {
		t.Fatalf("records at the new path = %v, want %v", got, atNew)
	}
}

// requirePlanAt checks that the plan's file and every record are at path, that
// its text is content, and that no note is left.
func (m *planMove) requirePlanAt(t *testing.T, path, content string) {
	t.Helper()
	kept, _, err := m.plans.List(t.Context(), testdbseed.DefaultProjectID)
	testutil.FailErr(t, "list plans", err)
	if len(kept) != 1 || kept[0].Path != path {
		t.Fatalf("plans = %+v, want only %q", kept, path)
	}
	m.requireFile(t, path, content)
	m.requireRecords(t, path)
	if _, open, err := m.mgr.Blueprints.OpenMove(t.Context(), testdbseed.DefaultProjectID); err != nil || open {
		t.Fatalf("open note = %t, %v; want none", open, err)
	}
}

// journalStop ends the program before or after one change of the journal. The
// file moves between NoteMove and CommitMove, so these are all the steps.
type journalStop struct {
	blueprint.MoveJournal
	step  string
	after bool
}

var errStopped = errors.New("program stopped")

func (s journalStop) at(step string, change func() error) error {
	if s.step == step && !s.after {
		panic(errStopped)
	}
	err := change()
	if s.step == step {
		panic(errStopped)
	}
	return err
}

func (s journalStop) NoteMove(ctx context.Context, move blueprint.Move) error {
	return s.at("note", func() error { return s.MoveJournal.NoteMove(ctx, move) })
}

func (s journalStop) DropMove(ctx context.Context, projectID string) error {
	return s.at("drop", func() error { return s.MoveJournal.DropMove(ctx, projectID) })
}

func (s journalStop) CommitMove(ctx context.Context, move blueprint.Move) (announce func(context.Context), err error) {
	err = s.at("commit", func() error {
		announce, err = s.MoveJournal.CommitMove(ctx, move)
		return err
	})
	return announce, err
}

func (m *planMove) retargetUntil(t *testing.T, stop journalStop) {
	t.Helper()
	stop.MoveJournal = m.plans.Moves
	m.plans.Moves = stop
	defer func() {
		if recover() == nil {
			t.Fatalf("the move never came to %q", stop.step)
		}
	}()
	_, err := m.retarget(t.Context())
	t.Logf("move ended with %v", err)
}

func (m *planMove) reject(t *testing.T, table string) (accept func()) {
	t.Helper()
	_, err := m.database.ExecContext(t.Context(), `CREATE TRIGGER reject_move BEFORE UPDATE ON `+table+` BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`)
	testutil.FailErr(t, "reject changes of "+table, err)
	return func() {
		_, err := m.database.ExecContext(t.Context(), `DROP TRIGGER reject_move`)
		testutil.FailErr(t, "accept changes of "+table, err)
	}
}

// Whatever the store keeps about a plan names the path where its file is, after
// a move and after a move that failed at any of its writes.
func TestEveryRecordOfAPlanNamesThePathOfItsFile(t *testing.T) {
	m := newPlanMove(t)
	for _, table := range slices.Sorted(maps.Keys(m.before)) {
		accept := m.reject(t, table)
		if _, err := m.retarget(t.Context()); err == nil {
			t.Fatalf("the move hid a failure in %s", table)
		}
		accept()
		m.requirePlanAt(t, m.from, m.content)
	}

	moved, err := m.retarget(t.Context())
	testutil.FailErr(t, "move plan", err)
	if moved != m.to {
		t.Fatalf("moved to %q, want %q", moved, m.to)
	}
	m.requirePlanAt(t, m.to, m.content)
	var status string
	testutil.FailErr(t, "read the grant", m.database.QueryRowContext(t.Context(), `SELECT status FROM blueprint_approvals WHERE project_id = ? AND path = ?`, testdbseed.DefaultProjectID, m.to).Scan(&status))
	if status != "approved" {
		t.Fatalf("grant at the new path = %q, want the plan's own", status)
	}
}

// However far a move came before the program stopped, the next start or the
// next use brings the file and all its records to one path.
func TestAPlanSurvivesAStopAtEveryStepOfItsMove(t *testing.T) {
	stops := []struct {
		name string
		stop journalStop
		// fails makes the records refuse the move, so that the file moves back.
		fails bool
		moves bool
	}{
		{name: "before the note", stop: journalStop{step: "note"}},
		{name: "before the file", stop: journalStop{step: "note", after: true}, moves: true},
		{name: "before the records", stop: journalStop{step: "commit"}, moves: true},
		{name: "after the records", stop: journalStop{step: "commit", after: true}, moves: true},
		{name: "before the note of a failed move goes", stop: journalStop{step: "drop"}, fails: true, moves: true},
		{name: "after the note of a failed move is gone", stop: journalStop{step: "drop", after: true}, fails: true},
	}
	resumes := map[string]func(*testing.T, *planMove){
		"start": func(t *testing.T, m *planMove) {
			testutil.FailErr(t, "recover", m.plans.RecoverMoves(t.Context()))
			testutil.FailErr(t, "recover again", m.plans.RecoverMoves(t.Context()))
		},
		"next use": func(t *testing.T, m *planMove) {
			_, err := m.plans.Get(t.Context(), testdbseed.DefaultProjectID, m.from)
			if err != nil && !errors.Is(err, blueprint.ErrNotFound) {
				t.Fatalf("read the old path: %v", err)
			}
		},
		"next workflow read": func(t *testing.T, m *planMove) {
			_, err := workflowblueprintfiles.ReadBlueprintFile(t.Context(), m.mgr.Blueprints, testdbseed.DefaultProjectID, m.dir, m.from)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("read the old path: %v", err)
			}
		},
	}
	for _, step := range stops {
		for name, resume := range resumes {
			for _, edited := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/edited=%t", step.name, name, edited), func(t *testing.T) {
					m := newPlanMove(t)
					accept := func() {}
					if step.fails {
						accept = m.reject(t, "workers")
					}
					m.retargetUntil(t, step.stop)
					accept()
					m.restart()
					want := m.content
					if edited {
						// Another program saves a new file. At the new path, where
						// nothing else can be the plan, it may even drop the id.
						at := m.from
						want += "\nEdited.\n"
						if !step.fails && step.stop.step == "commit" {
							at, want = m.to, "# Edited\n"
						}
						m.write(t, at, want)
					}
					resume(t, m)
					path := m.from
					if step.moves {
						path = m.to
					}
					m.requirePlanAt(t, path, want)
				})
			}
		}
	}
}

// A file that someone else put at one of the two paths keeps its bytes.
func TestAPlanMoveNeverReplacesAnotherFile(t *testing.T) {
	const other = "# Someone else's file\n"

	t.Run("at the new path", func(t *testing.T) {
		m := newPlanMove(t)
		m.retargetUntil(t, journalStop{step: "note", after: true})
		m.write(t, m.to, other)
		m.restart()
		testutil.FailErr(t, "recover", m.plans.RecoverMoves(t.Context()))
		m.requireFile(t, m.from, m.content)
		m.requireFile(t, m.to, other)
		m.requireRecords(t, m.from)
	})

	t.Run("at the old path", func(t *testing.T) {
		m := newPlanMove(t)
		m.reject(t, "workers")
		m.retargetUntil(t, journalStop{step: "commit"})
		m.write(t, m.from, other)
		m.restart()
		for range 2 {
			for name, use := range map[string]func() error{
				"open the plan":     func() error { _, err := m.plans.Get(t.Context(), testdbseed.DefaultProjectID, m.to); return err },
				"open the old path": func() error { _, err := m.plans.Get(t.Context(), testdbseed.DefaultProjectID, m.from); return err },
				"use any plan":      func() error { return m.plans.Settle(t.Context(), testdbseed.DefaultProjectID) },
			} {
				var unfinished *blueprint.UnfinishedMoveError
				if err := use(); !errors.As(err, &unfinished) || !unfinished.Occupied || unfinished.From != m.from || unfinished.To != m.to {
					t.Fatalf("%s = %v, want both paths named", name, err)
				}
			}
			listed, _, err := m.plans.List(t.Context(), testdbseed.DefaultProjectID)
			testutil.FailErr(t, "list plans", err)
			if len(listed) != 2 {
				t.Fatalf("listed plans = %+v, want both files", listed)
			}
			m.requireFile(t, m.from, other)
			m.requireFile(t, m.to, m.content)
		}
		another, err := m.plans.Create(t.Context(), testdbseed.DefaultProjectID, "Another plan", "", "", "")
		testutil.FailErr(t, "write another plan meanwhile", err)
		_, err = m.plans.Get(t.Context(), testdbseed.DefaultProjectID, another.Path)
		testutil.FailErr(t, "open another plan meanwhile", err)

		// Moving the other file away is enough, although the records still
		// can't change: the plan goes back.
		testutil.FailErr(t, "move the other file away", os.Rename(
			filepath.Join(m.dir, filepath.FromSlash(m.from)), filepath.Join(m.dir, "kept.md")))
		testutil.FailErr(t, "use any plan", m.plans.Settle(t.Context(), testdbseed.DefaultProjectID))
		m.requireFile(t, m.from, m.content)
		m.requireRecords(t, m.from)
	})

	t.Run("at the old path until the records can change", func(t *testing.T) {
		m := newPlanMove(t)
		accept := m.reject(t, "workers")
		m.retargetUntil(t, journalStop{step: "commit"})
		m.write(t, m.from, other)
		m.restart()
		accept()
		testutil.FailErr(t, "recover", m.plans.RecoverMoves(t.Context()))
		m.requireFile(t, m.from, other)
		m.requireFile(t, m.to, m.content)
		m.requireRecords(t, m.to)
	})
}

func TestAPlanDeletedDuringItsMoveIsMissing(t *testing.T) {
	m := newPlanMove(t)
	m.retargetUntil(t, journalStop{step: "note", after: true})
	testutil.FailErr(t, "delete the file", os.Remove(filepath.Join(m.dir, filepath.FromSlash(m.from))))
	m.restart()
	for _, path := range []string{m.from, m.to} {
		if _, err := m.plans.Get(t.Context(), testdbseed.DefaultProjectID, path); !errors.Is(err, blueprint.ErrNotFound) {
			t.Fatalf("read %s = %v, want %v", path, err, blueprint.ErrNotFound)
		}
	}
	m.requireRecords(t, m.from)
}

func grant(t *testing.T, database db.Handle, path, status string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `
		INSERT INTO blueprint_approvals(project_id, path, content_digest, status, approved_at, approved_via, approved_by_person_id, session_id)
		VALUES (?, ?, 'digest', ?, '2026-01-01T00:00:00Z', 'chat', (SELECT id FROM people WHERE role = 'owner'), 'sess-1')`,
		testdbseed.DefaultProjectID, path, status)
	testutil.FailErr(t, "insert grant", err)
}

// seedRecordsOfPlan stores one record of each kind that names a plan.
func seedRecordsOfPlan(t *testing.T, repositories *store.Repositories, path string) {
	t.Helper()
	ctx, database := t.Context(), repositories.DB()
	grant(t, database, path, "approved")
	testdbseed.InsertSessionWorkflowRun(t, database, "run", "sess-1", string(api.WorkflowRunStatusRunning))
	vars, err := json.Marshal(runstate.SetHumanApprovalBlueprintPath(nil, path))
	testutil.FailErr(t, "encode run variables", err)
	_, err = database.ExecContext(ctx, `UPDATE workflow_runs SET blueprint_path = ?, vars_json = ? WHERE id = 'run'`, path, string(vars))
	testutil.FailErr(t, "bind run", err)
	_, err = database.ExecContext(ctx, `
		INSERT INTO workers(id, project_id, session_id, name, agent_type, scope_mode, blueprint_path, operation_id, created_at, updated_at)
		VALUES ('worker', ?, 'sess-1', 'builder', 'general', 'write', ?, 'operation', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
		testdbseed.DefaultProjectID, path)
	testutil.FailErr(t, "insert worker", err)
	testutil.FailErr(t, "append card", repositories.Transcript.AppendMessages(ctx, "sess-1", api.Message{
		ID: "card", Role: api.MessageRoleAssistant, Kind: api.MessageKindBlueprint, Content: "The plan",
		Blueprint: &api.BlueprintMeta{BlueprintPath: path},
	}))
	testdbseed.InsertSession(t, database, "waiting", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "store waiting plan", workflowpersistence.NewSessionScaffoldSQLStore(database).ChangeVars(ctx, "waiting", func(vars map[string]any) map[string]any {
		return runstate.SetPendingBlueprintLaunchPath(vars, path)
	}))
}

// recordsNaming counts, per table, the stored values that contain path.
func recordsNaming(t *testing.T, database db.Handle, path string) map[string]int {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `
		SELECT tables.name, columns.name FROM sqlite_master AS tables JOIN pragma_table_info(tables.name) AS columns
		WHERE tables.type = 'table' AND tables.sql NOT LIKE 'CREATE VIRTUAL%'`)
	testutil.FailErr(t, "list columns", err)
	var columns [][2]string
	for rows.Next() {
		var column [2]string
		testutil.FailErr(t, "read column", rows.Scan(&column[0], &column[1]))
		columns = append(columns, column)
	}
	testutil.FailErr(t, "list columns", rows.Err())
	testutil.FailErr(t, "close columns", rows.Close())
	named := make(map[string]int)
	for _, column := range columns {
		var count int
		testutil.FailErr(t, "count values in "+column[0], database.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM "`+column[0]+`" WHERE instr(CAST("`+column[1]+`" AS TEXT), ?) > 0`, path).Scan(&count))
		if count > 0 {
			named[column[0]] += count
		}
	}
	return named
}
