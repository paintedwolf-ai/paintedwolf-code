package blueprints_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprintfile"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whatever the store keeps about a plan names the path where its file is, after
// a move and after a move that failed at any of its writes.
func TestEveryRecordOfAPlanNamesThePathOfItsFile(t *testing.T) {
	const project, title = testdbseed.DefaultProjectID, "Workspace layout"
	ctx := t.Context()
	mgr, repositories, plans, _ := testManager(t)
	database := repositories.DB()
	plan, err := plans.Create(ctx, project, blueprintfile.PlaceholderTitle, "", "plan", "")
	testutil.FailErr(t, "create plan", err)
	from, to := plan.Path, blueprint.ConventionPath("workspace-layout.md")
	seedRecordsOfPlan(t, repositories, from)
	grant(t, database, to, "revoked")

	before, beforeAtNew := recordsNaming(t, database, from), recordsNaming(t, database, to)
	tables := slices.Sorted(maps.Keys(before))
	if want := []string{"blueprint_approvals", "messages", "session_workflow_scaffold", "workers", "workflow_runs"}; !slices.Equal(tables, want) {
		t.Fatalf("fixture names the plan in %v, want %v", tables, want)
	}
	requireUnmoved := func(step string) {
		t.Helper()
		kept, _, err := plans.List(ctx, project)
		testutil.FailErr(t, "list plans", err)
		if len(kept) != 1 || kept[0].Path != from {
			t.Fatalf("%s: plans = %+v, want only %q", step, kept, from)
		}
		if after := recordsNaming(t, database, from); !maps.Equal(after, before) {
			t.Fatalf("%s: records of the plan = %v, want %v", step, after, before)
		}
		if after := recordsNaming(t, database, to); !maps.Equal(after, beforeAtNew) {
			t.Fatalf("%s: records at the new path = %v, want %v", step, after, beforeAtNew)
		}
	}

	for _, table := range tables {
		_, err := database.ExecContext(ctx, `CREATE TRIGGER reject_move BEFORE UPDATE ON `+table+` BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`)
		testutil.FailErr(t, "reject changes of "+table, err)
		_, err = mgr.Blueprints.Creator.RetargetToTitle(ctx, project, from, title)
		if err == nil {
			t.Fatalf("the move hid a failure in %s", table)
		}
		_, err = database.ExecContext(ctx, `DROP TRIGGER reject_move`)
		testutil.FailErr(t, "accept changes of "+table, err)
		requireUnmoved(table)
	}

	files := plans.Store
	stopped, stop := context.WithCancel(ctx)
	plans.Store = stopAfterRename{Store: files, stop: stop}
	if _, err := plans.RetargetToTitle(stopped, project, from, title); !errors.Is(err, context.Canceled) {
		t.Fatalf("move stopped before its commit = %v, want %v", err, context.Canceled)
	}
	plans.Store = files
	requireUnmoved("commit")

	moved, err := plans.RetargetToTitle(ctx, project, from, title)
	testutil.FailErr(t, "move plan", err)
	kept, _, err := plans.List(ctx, project)
	testutil.FailErr(t, "list plans", err)
	if moved != to || len(kept) != 1 || kept[0].Path != to {
		t.Fatalf("moved to %q, plans = %+v, want only %q", moved, kept, to)
	}
	if left := recordsNaming(t, database, from); len(left) != 0 {
		t.Fatalf("records still name the old path: %v", left)
	}
	if after := recordsNaming(t, database, to); !maps.Equal(after, before) {
		t.Fatalf("records at the new path = %v, want %v", after, before)
	}
	var status string
	testutil.FailErr(t, "read the grant", database.QueryRowContext(ctx, `SELECT status FROM blueprint_approvals WHERE project_id = ? AND path = ?`, project, to).Scan(&status))
	if status != "approved" {
		t.Fatalf("grant at the new path = %q, want the plan's own", status)
	}
}

type stopAfterRename struct {
	blueprint.Store
	stop context.CancelFunc
}

func (s stopAfterRename) Rename(ctx context.Context, projectID, from, to string) error {
	defer s.stop()
	return s.Store.Rename(ctx, projectID, from, to)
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
