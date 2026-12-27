package session

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	_ "modernc.org/sqlite"
)

type chatScratch struct {
	id, scratch, database string
}

func (f scratchFixture) unrelatedChat(t *testing.T) *api.Session {
	t.Helper()
	other, err := f.store.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create unrelated session", err)
	return other
}

func (f scratchFixture) saveChatScratch(t *testing.T, sess *api.Session) chatScratch {
	t.Helper()
	dir := f.toolContext(t, sess).Host.SessionScratchDir
	name, err := f.folders.SessionName(t.Context(), sess.ID)
	testutil.FailErr(t, "resolve session name", err)
	testutil.FailErr(t, "create database directory", f.folders.CreateDatabase(name))
	database, err := f.folders.DatabasePath(name)
	testutil.FailErr(t, "locate database directory", err)
	db, err := sql.Open("sqlite", filepath.Join(database, "saved.sqlite"))
	testutil.FailErr(t, "open database", err)
	_, err = db.ExecContext(t.Context(), "CREATE TABLE saved AS SELECT ? AS id", sess.ID)
	testutil.FailErr(t, "close database", db.Close())
	testutil.FailErr(t, "write session row", err)
	return chatScratch{id: sess.ID, scratch: dir, database: database}
}

func (c chatScratch) checkRemoved(t *testing.T) {
	t.Helper()
	for _, dir := range []string{c.scratch, c.database} {
		if _, err := os.Lstat(dir); !os.IsNotExist(err) {
			t.Fatalf("expected %q to be removed: %v", dir, err)
		}
	}
}

func (c chatScratch) checkKept(t *testing.T) {
	t.Helper()
	if info, err := os.Stat(c.scratch); err != nil || !info.IsDir() {
		t.Fatalf("lost scratch for %s: %v", c.id, err)
	}
	saved := url.URL{Scheme: "file", Path: filepath.Join(c.database, "saved.sqlite"), RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", saved.String())
	testutil.FailErr(t, "reopen database", err)
	var id string
	err = db.QueryRowContext(t.Context(), "SELECT id FROM saved").Scan(&id)
	testutil.FailErr(t, "close database", db.Close())
	testutil.FailErr(t, "read session row", err)
	if id != c.id {
		t.Fatalf("database holds session %q, want %q", id, c.id)
	}
}

func TestDeletingAChatRemovesScratchForItsWholeTree(t *testing.T) {
	f := newScratchFixture(t)
	root := f.saveChatScratch(t, f.root)
	worker := f.saveChatScratch(t, f.worker)
	other := f.saveChatScratch(t, f.unrelatedChat(t))

	testutil.FailErr(t, "delete chat", f.mgr.Chats.Delete(t.Context(), f.root.ID))
	root.checkRemoved(t)
	worker.checkRemoved(t)
	other.checkKept(t)
}

func TestReclaimScratchProtectsActiveChatAcrossFolderSpellings(t *testing.T) {
	for _, area := range []string{"output", "database", "all"} {
		t.Run(area, func(t *testing.T) {
			f := newScratchFixture(t)
			active := f.saveChatScratch(t, f.root)
			dirs, err := f.folders.DirectoriesFor(t.Context(), f.root.ID)
			testutil.FailErr(t, "locate work areas", err)
			upper := filepath.Join(filepath.Dir(dirs.Output), strings.ToUpper(filepath.Base(dirs.Output)))
			if _, err := os.Stat(upper); os.IsNotExist(err) {
				t.Skip("case-sensitive volume")
			} else if err != nil {
				t.Fatal(err)
			}
			for kind, path := range map[string]string{"scratch": active.scratch, "output": dirs.Output, "database": active.database} {
				if area == "all" || area == kind {
					alias := filepath.Join(filepath.Dir(path), strings.ToUpper(filepath.Base(path)))
					testutil.FailErr(t, "change folder case", os.Rename(path, alias))
				}
			}
			turn := f.mgr.Runner.Execution.Prompt.Acquire(f.root.ID)
			turn.Lock()
			err = f.mgr.Runner.Execution.ReclaimScratch(t.Context())
			turn.Unlock()
			testutil.FailErr(t, "reclaim while active", err)
			active.checkKept(t)
			if _, err := os.Stat(dirs.Output); err != nil {
				t.Fatalf("active output missing: %v", err)
			}
		})
	}
}

func TestReclaimScratchKeepsChatsWithATurnInFlight(t *testing.T) {
	f := newScratchFixture(t)
	root := f.saveChatScratch(t, f.root)
	other := f.saveChatScratch(t, f.unrelatedChat(t))
	legacy, err := f.folders.Ensure(f.worker.ID)
	testutil.FailErr(t, "prepare legacy worker scratch", err)
	testutil.FailErr(t, "write legacy worker scratch", os.WriteFile(filepath.Join(legacy.Scratch, "draft.md"), []byte("x"), 0600))
	testutil.FailErr(t, "migrate worker scratch", f.folders.MigrateLegacy(t.Context()))
	worker := f.saveChatScratch(t, f.worker)

	turn := f.mgr.Runner.Execution.Prompt.Acquire(f.worker.ID)
	turn.Lock()
	err = f.mgr.Runner.Execution.ReclaimScratch(t.Context())
	turn.Unlock()
	testutil.FailErr(t, "reclaim scratch", err)
	root.checkRemoved(t)
	other.checkRemoved(t)
	worker.checkKept(t)
	if _, err := os.Stat(filepath.Join(worker.scratch, "draft.md")); err != nil {
		t.Fatalf("scratch of a session mid-turn was removed: %v", err)
	}

	testutil.FailErr(t, "reclaim after turn", f.mgr.Runner.Execution.ReclaimScratch(t.Context()))
	worker.checkRemoved(t)
}
