package database

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A chat whose saved names cannot be read while the engine starts gets its
// databases back at the first request that can read them.
func TestChatRecoversDatabasesAfterAnUnreadableStart(t *testing.T) {
	f := newComposedProgramFixture(t)
	ctx := t.Context()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "root", f.Dir)
	_, err := f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE project_id=? AND kind!='outside'", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "assign project variables", err)
	_, err = f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name='abcdefghij' WHERE id=?", f.Session)
	testutil.FailErr(t, "folder assignment", err)
	sessions := sessionstore.NewSQL(f.Database).Sessions
	folders := scratch.New(t.TempDir())
	folders.BindNames(sessions)
	private, err := folders.DatabasePath("abcdefghij")
	testutil.FailErr(t, "saved names folder", err)
	testutil.FailErr(t, "create saved names", folders.CreateDatabase("abcdefghij"))
	names := filepath.Join(private, "bindings.sqlite")
	testutil.FailErr(t, "damage saved names", os.WriteFile(names, []byte("not a database"), 0o600))

	service := sessionscope.New(sessions)
	service.SetProjects(project.NewSQLRegistry(f.Database))
	testutil.FailErr(t, "bind databases", service.BindDatabases(ctx, folders, f.Boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", service.CloseDatabases()) })
	sess, err := sessions.Get(ctx, f.Session)
	testutil.FailErr(t, "session", err)
	if frame, err := service.DatabaseFrame(ctx, sess, ""); frame != nil || !errors.Is(err, workspace.ErrUnreadable) {
		t.Fatalf("a chat without readable saved names got %v, %v", frame, err)
	}
	testutil.FailErr(t, "remove damage", os.Remove(names))
	if frame, err := service.DatabaseFrame(ctx, sess, ""); frame == nil || err != nil {
		t.Fatal("the chat's databases stayed unavailable after its saved names became readable")
	}
}
