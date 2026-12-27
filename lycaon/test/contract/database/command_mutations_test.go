package database

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type mutationJob struct{ project, parent, child string }

func (j mutationJob) DatabaseAssignment(_ context.Context, project, parent, child string) (string, int64, error) {
	if j != (mutationJob{project, parent, child}) {
		return "", 0, workspace.ErrStale
	}
	return "active", 1, nil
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
			if actor == "worker" {
				sess, err = sessions.CreateChild(ctx, root, api.SpawnChildRequest{AgentType: "implementer"})
				testutil.FailErr(t, "create worker", err)
				c.service.BindDatabaseWorkers(mutationJob{root.ProjectID, root.ID, sess.ID})
				c.f.Seed.Session = sess.ID
			}
			c.f.Configure = func(tc *tools.ToolContext) {
				if actor == "worker" {
					tc.Identity.WorkerJobID = "active"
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
		})
	}
}
