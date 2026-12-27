package database

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/execution"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func bindMutationWorker(t *testing.T, c savedChat, root, child *api.Session) (func(*tools.ToolContext), *execution.Lifetime) {
	t.Helper()
	ctx := t.Context()
	db := c.f.Database
	dir := testbaseline.DataDir(t, db)
	services := worker.NewSQLServices(db, 1)
	queue := services.Queue
	queue.Branches.SetBaselineStore(sourceledger.New(db, filepath.Join(dir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetProjectStore(project.NewSQLRegistry(db))
	queue.Branches.SetWorkerWorkspaceManager(workspace.NewManager(filepath.Join(dir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{}))
	host := session.NewHost(sessionstore.NewSQL(db), session.Models{Limits: settings.DefaultSessionLimits()}, nil)
	host.SetScratchFolders(c.folders)
	host.SetWorkerQueue(services.Tasks, queue, queue.Branches)
	t.Cleanup(host.Workers.Workspaces.Close)
	c.service.BindDatabaseWorkers(services.Tasks)
	job, err := queue.EnqueueWithProjectID(ctx, root.ProjectID, api.WorkerTask{
		ParentSessionID: root.ID, AgentType: "implementer", Brief: "save rows", Prompt: "save rows",
		ExecutionTarget: api.ExecutionTargetLocal, WorkspacePath: c.f.Dir, WorkspaceRootID: "root",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"work.txt"}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{ClaimedBy: "runner", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	if claimed == nil || claimed.ID != job {
		t.Fatal("worker did not claim its job")
	}
	testutil.FailErr(t, "bind child", queue.SetChildSessionID(ctx, job, child.ID))
	c.f.Seed.Session = child.ID
	return func(tc *tools.ToolContext) {
		tc.Identity.WorkerJobID = job
		tc.Source.WorkerCoord = host.Workers.Workspaces
	}, host.Runner.Execution
}

// Each observation is a new invocation. Only the database can carry changes
// between them, including after a failure in the middle of a transaction.
func TestSavedRowsAcrossCommands(t *testing.T) {
	for _, actor := range []string{"chat", "worker"} {
		t.Run(actor, func(t *testing.T) {
			ctx := t.Context()
			c := newSavedChat(t)
			c.bind(t)
			sessions := sessionstore.NewSQL(c.f.Database).Sessions
			root, err := sessions.SetMode(ctx, c.sess.ID, api.SessionModeAgent)
			testutil.FailErr(t, "enable writes", err)
			sess := root
			var bindWorker func(*tools.ToolContext)
			var life *execution.Lifetime
			if actor == "worker" {
				sess, err = sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: "implementer"})
				testutil.FailErr(t, "create worker", err)
				bindWorker, life = bindMutationWorker(t, c, root, sess)
			}
			c.f.Configure = func(tc *tools.ToolContext) {
				if bindWorker != nil {
					bindWorker(tc)
				}
				tc.Source.Roots[0].ID, tc.Source.ActiveRootID = "root", "root"
				tc.Source.AskMode = sess.Mode == api.SessionModeAsk
				frame, err := c.service.DatabaseFrame(ctx, sess, tc.ProfileID())
				testutil.FailErr(t, "resolve database", err)
				tc.Host.Databases = frame
			}
			run := func(sql string, success bool, want string) {
				t.Helper()
				got := callComposedProgram(t, c.f, `sqlite3 "$db/root.db" "`+sql+`"`)
				if (got.Status == 0) != success || got.Stdout != want {
					t.Fatalf("%s: %+v", sql, got)
				}
			}
			const read = "SELECT n FROM work ORDER BY n"
			run("CREATE TABLE work(n UNIQUE); INSERT INTO work VALUES(1),(2)", true, "")
			if life != nil {
				turn := life.Prompt.Acquire(sess.ID)
				turn.Lock()
				err := life.ReclaimScratch(ctx)
				turn.Unlock()
				testutil.FailErr(t, "clear between worker commands", err)
				run(read, true, "1\n2\n")
			}
			run("UPDATE work SET n=3 WHERE n=1", true, "")
			run(read, true, "2\n3\n")
			run("BEGIN; DELETE FROM work WHERE n=2; INSERT INTO work VALUES(3); COMMIT", false, "")
			run(read, true, "2\n3\n")
			run("DELETE FROM work WHERE n=2", true, "")
			run(read, true, "3\n")
			run("DROP TABLE work; CREATE TABLE work AS SELECT 9 AS n", true, "")
			run(read, true, "9\n")

			profile := c.f.defaultProfile
			profile.CommandEffects, err = toolcontract.NewCommandEffects(toolcontract.CommandReadOnly)
			testutil.FailErr(t, "read-only profile", err)
			c.f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
				return []sandbox.ToolProfile{profile}
			})
			run("DELETE FROM work", false, "")
			run(read, true, "9\n")
			c.f.ResetProfile()
			_, err = sessions.SetMode(ctx, root.ID, api.SessionModeAsk)
			testutil.FailErr(t, "switch to Ask", err)
			sess, err = sessions.Get(ctx, sess.ID)
			testutil.FailErr(t, "reload session", err)
			run("DROP TABLE work", false, "")
			run(read, true, "9\n")
			if life != nil {
				testutil.FailErr(t, "clear after the worker turn", life.ReclaimScratch(ctx))
				run(read, false, "")
			}
		})
	}
}
