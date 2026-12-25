package database

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

const savedChatName = "abcdefghij"

// savedChat is a chat with one folder whose databases live in session folders.
type savedChat struct {
	f       *databaseFixture
	folders *scratch.Folders
	service *sessionscope.Service
	sess    *api.Session
}

func newSavedChat(t *testing.T) savedChat {
	t.Helper()
	c := savedChat{f: newComposedProgramFixture(t), folders: scratch.New(t.TempDir())}
	ctx := t.Context()
	testdbseed.InsertProjectRootWithID(t, c.f.Database, testdbseed.DefaultProjectID, "root", c.f.Dir)
	_, err := c.f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE project_id=? AND kind!='outside'", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "assign project variables", err)
	_, err = c.f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name=? WHERE id=?", savedChatName, c.f.Session)
	testutil.FailErr(t, "folder assignment", err)
	sessions := sessionstore.NewSQL(c.f.Database).Sessions
	c.folders.BindNames(sessions)
	c.service = sessionscope.New(sessions)
	c.service.SetProjects(project.NewSQLRegistry(c.f.Database))
	c.sess, err = sessions.Get(ctx, c.f.Session)
	testutil.FailErr(t, "session", err)
	return c
}

func (c savedChat) bind(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "bind databases", c.service.BindDatabases(t.Context(), c.folders, c.f.Boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close database views", c.service.CloseDatabases()) })
}

// open returns the folder's database as the chat reads it now.
func (c savedChat) open(t *testing.T) (context.Context, *workspace.Frame, workspace.Entry) {
	t.Helper()
	ctx := sandbox.WithSessionID(t.Context(), c.f.Session)
	frame, err := c.service.DatabaseFrame(ctx, c.sess, "fixture")
	testutil.FailErr(t, "database frame", err)
	return ctx, frame, frame.Entries()[0]
}

// run gives a script to the folder's database. A reviewed run passes the
// chat's review of destructive writes, which nobody answers here.
func (c savedChat) run(t *testing.T, script string, reviewed bool) (string, error) {
	t.Helper()
	ctx, frame, entry := c.open(t)
	in, err := frame.ReviewOperand(entry, databaseCacheBudget(t), true)
	testutil.FailErr(t, "open database", err)
	var out bytes.Buffer
	in.Args, in.Stdout, in.OperationID = append(in.Args, script), &out, uuid.NewString()
	in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
	if reviewed {
		in.AdmitWrite = frame.WriteGate(entry, nil, nil).Admit
	}
	_, err = shell.Run(ctx, in)
	return out.String(), err
}

// Clearing a chat's databases while one is in use removes nothing. The next
// attempt leaves no bytes behind, and the chat then starts from an empty one.
func TestClearedDatabasesReopenEmpty(t *testing.T) {
	c := newSavedChat(t)
	c.bind(t)
	const read = "SELECT item,note FROM queue"
	_, err := c.run(t, "CREATE TABLE queue(item,note); INSERT INTO queue VALUES('a','checked')", false)
	testutil.FailErr(t, "save", err)
	stored := func() int64 {
		t.Helper()
		present, size, err := c.folders.Inventory(t.Context(), scratch.Investigations)
		testutil.FailErr(t, "measure", err)
		if present != (size > 0) {
			t.Fatalf("present %v with %d bytes", present, size)
		}
		return size
	}
	if stored() == 0 {
		t.Fatal("the saved table holds no bytes")
	}
	ctx, frame, entry := c.open(t)
	in, err := frame.ReviewOperand(entry, databaseCacheBudget(t), true)
	testutil.FailErr(t, "open database", err)
	attempted := false
	in.Args, in.Stdout, in.OperationID = append(in.Args, "UPDATE queue SET note=note"), &bytes.Buffer{}, uuid.NewString()
	in.AdmitWrite = func(context.Context, shell.Write) error {
		attempted = true
		if err := c.folders.Remove(savedChatName); !errors.Is(err, workspace.ErrBusy) {
			t.Errorf("clear during use: %v", err)
		}
		return nil
	}
	if _, err := shell.Run(ctx, in); err != nil || !attempted {
		t.Fatalf("use the database: attempted=%v %v", attempted, err)
	}
	if rows, err := c.run(t, read, false); err != nil || rows != "a|checked\n" {
		t.Fatalf("after a refused clear: %q %v", rows, err)
	}
	testutil.FailErr(t, "clear", c.folders.Remove(savedChatName))
	if left := stored(); left != 0 {
		t.Fatalf("clearing left %d bytes", left)
	}
	if rows, err := c.run(t, read, false); err == nil || rows != "" {
		t.Fatalf("a cleared table answered %q", rows)
	}
	if rows, err := c.run(t, "CREATE TABLE queue(item,note); "+read, false); err != nil || rows != "" {
		t.Fatalf("after a clear: %q %v", rows, err)
	}
}

// Running the script that fills a queue again keeps every row and note. What
// would replace them waits for the person.
func TestRerunningAQueueScriptKeepsRowsAndNotes(t *testing.T) {
	c := newSavedChat(t)
	c.bind(t)
	const fill = "CREATE TABLE queue(item TEXT PRIMARY KEY,note TEXT); INSERT INTO queue(item) VALUES('a'),('b')"
	_, err := c.run(t, fill+"; UPDATE queue SET note='checked' WHERE item='a'", false)
	testutil.FailErr(t, "fill", err)
	for script, accepted := range map[string]bool{
		fill:                                  false,
		"DROP TABLE IF EXISTS queue; " + fill: false,
		"DELETE FROM queue; INSERT INTO queue(item) VALUES('a'),('b')":                                                     false,
		"INSERT OR REPLACE INTO queue(item) VALUES('a'),('b')":                                                             false,
		"CREATE TABLE IF NOT EXISTS queue(item TEXT PRIMARY KEY,note TEXT); INSERT OR IGNORE INTO queue(item) VALUES('a')": true,
	} {
		t.Run(script, func(t *testing.T) {
			if _, err := c.run(t, script, true); (err == nil) != accepted {
				t.Errorf("accepted %v: %v", accepted, err)
			}
			if rows, err := c.run(t, "SELECT item,note FROM queue ORDER BY item", false); err != nil || rows != "a|checked\nb|\n" {
				t.Errorf("rows %q %v", rows, err)
			}
		})
	}
}

// A chat whose saved names cannot be read while the engine starts gets its
// databases back at the first request that can read them.
func TestChatRecoversDatabasesAfterAnUnreadableStart(t *testing.T) {
	c := newSavedChat(t)
	ctx := t.Context()
	private, err := c.folders.DatabasePath(savedChatName)
	testutil.FailErr(t, "saved names folder", err)
	testutil.FailErr(t, "create saved names", c.folders.CreateDatabase(savedChatName))
	names := filepath.Join(private, "bindings.sqlite")
	testutil.FailErr(t, "damage saved names", os.WriteFile(names, []byte("not a database"), 0o600))
	c.bind(t)
	if frame, err := c.service.DatabaseFrame(ctx, c.sess, ""); frame != nil || !errors.Is(err, workspace.ErrUnreadable) {
		t.Fatalf("a chat without readable saved names got %v, %v", frame, err)
	}
	refs, err := c.service.Roots(ctx, c.sess)
	testutil.FailErr(t, "folders", err)
	// projected reports what the standing block and a change notice carry.
	projected := func(profile string) [2][2]bool {
		t.Helper()
		standing, _ := prompts.WorkspaceRootRows(refs, c.sess.WorkspaceRootID)
		notice := prompts.RootsChangedKickData(projectroot.DiffRoots(nil, refs), refs, c.sess.WorkspaceRootID)
		c.service.RefreshDatabaseRows(ctx, c.sess.ID, profile, notice)
		var out [2][2]bool
		for i, rows := range [][]map[string]any{c.service.ProjectDatabases(ctx, c.sess.ID, profile, standing), notice["after"].([]map[string]any)} {
			_, bound := rows[0]["database_candidate"]
			out[i] = [2]bool{bound, rows[0]["databases_unread"] == true}
		}
		return out
	}
	if got := projected("fixture"); got != [2][2]bool{{false, true}, {false, true}} {
		t.Errorf("unreadable databases projected as bound, unread = %v", got)
	}
	if got := projected("without databases"); got != [2][2]bool{} {
		t.Errorf("a reader without databases got %v", got)
	}
	testutil.FailErr(t, "remove damage", os.Remove(names))
	if frame, err := c.service.DatabaseFrame(ctx, c.sess, ""); frame == nil || err != nil {
		t.Fatal("the chat's databases stayed unavailable after its saved names became readable")
	}
	if got := projected("fixture"); got != [2][2]bool{{true, false}, {true, false}} {
		t.Errorf("readable databases projected as bound, unread = %v", got)
	}
}

// One chat whose record cannot be read keeps no other chat from its databases.
// Its folder and its name stay taken, and it goes on once the record is read.
func TestUnreadableChatRecordStaysWithItsChat(t *testing.T) {
	c := newSavedChat(t)
	ctx := t.Context()
	const other, otherName = "other-chat", "klmnopqrst"
	testdbseed.InsertSession(t, c.f.Database, other, testdbseed.DefaultProjectID)
	_, err := c.f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name=?, title='Other' WHERE id=?", otherName, other)
	testutil.FailErr(t, "second folder assignment", err)
	// The host reserves "db" itself, so a folder has it and the chat gets a name of its own.
	_, err = c.f.Database.ExecContext(ctx, "UPDATE project_roots SET variable='db' WHERE id='root'")
	testutil.FailErr(t, "folder name", err)
	c.bind(t)
	_, err = c.run(t, "CREATE TABLE note(body); INSERT INTO note VALUES('kept')", false)
	testutil.FailErr(t, "save", err)
	_, before, _ := c.open(t)
	namespace := before.Namespace()
	if namespace == "db" {
		t.Fatal("the chat's databases took the folder's name")
	}
	testutil.FailErr(t, "saved names of the second chat", c.folders.CreateDatabase(otherName))
	testutil.FailErr(t, "stop", c.service.CloseDatabases())

	var created string
	testutil.FailErr(t, "record", c.f.Database.QueryRowContext(ctx, "SELECT created_at FROM sessions WHERE id=?", c.f.Session).Scan(&created))
	setCreated := func(value string) {
		t.Helper()
		_, err := c.f.Database.ExecContext(ctx, "UPDATE sessions SET created_at=? WHERE id=?", value, c.f.Session)
		testutil.FailErr(t, "change the record", err)
	}
	setCreated("no date")
	sessions := sessionstore.NewSQL(c.f.Database).Sessions
	registry := project.NewSQLRegistry(c.f.Database)
	c.service = sessionscope.New(sessions)
	c.service.SetProjects(registry)
	c.bind(t)

	if frame, err := c.service.DatabaseFrame(sandbox.WithSessionID(ctx, c.f.Session), c.sess, "fixture"); frame != nil || !errors.Is(err, workspace.ErrUnreadable) {
		t.Errorf("a chat whose record is unreadable got %v, %v", frame, err)
	}
	second, err := sessions.Get(ctx, other)
	testutil.FailErr(t, "second chat", err)
	frame, err := c.service.DatabaseFrame(sandbox.WithSessionID(ctx, other), second, "fixture")
	testutil.FailErr(t, "the other chat's databases", err)
	if len(frame.Entries()) == 0 {
		t.Error("the other chat has no database")
	}
	if id, found, err := c.folders.SessionFor(ctx, savedChatName); err != nil || !found || id != c.f.Session {
		t.Errorf("the folder belongs to %q, %v, %v", id, found, err)
	}
	if _, err := registry.AttachRoot(ctx, testdbseed.DefaultProjectID, project.AttachRootParams{Path: t.TempDir(), Label: namespace}); !errors.Is(err, project.ErrReservedRootLabel) {
		t.Errorf("another folder took the name of its databases: %v", err)
	}

	setCreated(created)
	if rows, err := c.run(t, "SELECT body FROM note", false); err != nil || rows != "kept\n" {
		t.Errorf("after the record is readable: %q %v", rows, err)
	}
}

// A folder that cannot be checked is not gone. Its database stays named and
// closed for that request, beside the others, and the next request asks again.
func TestUncheckedFolderIsNotAMissingOne(t *testing.T) {
	c := newSavedChat(t)
	ctx := sandbox.WithSessionID(t.Context(), c.f.Session)
	outer := filepath.Join(t.TempDir(), "outer")
	folder, aside := filepath.Join(outer, "second"), outer+"-aside"
	testutil.FailErr(t, "second folder", os.MkdirAll(folder, 0o700))
	testdbseed.InsertProjectRootWithID(t, c.f.Database, testdbseed.DefaultProjectID, "second", folder)
	_, err := c.f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE id='second'")
	testutil.FailErr(t, "assign the folder's variable", err)
	c.bind(t)
	capture := func() (*workspace.Frame, workspace.Entry, workspace.Entry) {
		t.Helper()
		frame, err := c.service.DatabaseFrame(ctx, c.sess, "fixture")
		testutil.FailErr(t, "database frame", err)
		entries := frame.Entries()
		if len(entries) != 2 || entries[1].RootID() != "second" {
			t.Fatalf("databases %+v", entries)
		}
		return frame, entries[0], entries[1]
	}
	before, _, known := capture()

	// A link that leads to itself keeps the folder from being read.
	testutil.FailErr(t, "set the folder aside", os.Rename(outer, aside))
	testutil.FailErr(t, "loop", os.Symlink(outer, outer))
	during, first, unread := capture()
	for name, seen := range map[string]struct {
		frame *workspace.Frame
		entry workspace.Entry
	}{"captured before": {before, known}, "captured now": {during, unread}} {
		if err := seen.frame.Authorize(ctx, seen.entry.Key); !errors.Is(err, workspace.ErrFolderUnread) {
			t.Errorf("%s: an unchecked folder answered %v", name, err)
		}
		if err := seen.frame.Authorize(ctx, first.Key); err != nil {
			t.Errorf("%s: the other folder answered %v", name, err)
		}
		if listed, err := seen.frame.Visible(ctx); err != nil || len(listed) != 3 {
			t.Errorf("%s: listed %+v, %v", name, listed, err)
		}
	}
	refs, err := c.service.Roots(ctx, c.sess)
	testutil.FailErr(t, "folders", err)
	rows, _ := prompts.WorkspaceRootRows(refs, c.sess.WorkspaceRootID)
	for _, row := range c.service.ProjectDatabases(ctx, c.sess.ID, "fixture", rows) {
		_, bound := row["database_candidate"]
		if gone := row["id"] == "second"; bound == gone || (row["database_folder_unchecked"] == true) != gone {
			t.Errorf("projected %+v", row)
		}
	}

	testutil.FailErr(t, "remove the loop", os.Remove(outer))
	if err := before.Authorize(ctx, known.Key); !errors.Is(err, workspace.ErrStale) {
		t.Errorf("a missing folder answered %v", err)
	}
	testutil.FailErr(t, "bring the folder back", os.Rename(aside, outer))
	if err := before.Authorize(ctx, known.Key); !errors.Is(err, workspace.ErrStale) {
		t.Errorf("a folder that was gone answered %v", err)
	}
	testutil.FailErr(t, "a request that began while the folder was unread", during.Authorize(ctx, unread.Key))
	during, _, again := capture()
	testutil.FailErr(t, "use the folder again", during.Authorize(ctx, again.Key))
	testutil.FailErr(t, "set the folder aside", os.Rename(outer, aside))
	testutil.FailErr(t, "loop", os.Symlink(outer, outer))
	if err := during.Authorize(ctx, again.Key); !errors.Is(err, workspace.ErrFolderUnread) {
		t.Errorf("an unchecked folder answered %v", err)
	}
	testutil.FailErr(t, "remove the loop", os.Remove(outer))
	testutil.FailErr(t, "bring the folder back", os.Rename(aside, outer))
	testutil.FailErr(t, "the same request reads the folder again", during.Authorize(ctx, again.Key))
}
