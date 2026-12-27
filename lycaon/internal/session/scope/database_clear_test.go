package scope

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/pkg/api"
)

type clearTestStore struct {
	sess api.Session
	name string
}

func (s *clearTestStore) Get(_ context.Context, id string) (*api.Session, error) {
	if id != s.sess.ID {
		return nil, store.ErrSessionNotFound
	}
	cp := s.sess
	return &cp, nil
}

func (s *clearTestStore) GetWorktreeBinding(context.Context, string) (*store.WorktreeBinding, bool, error) {
	return nil, false, nil
}

func (s *clearTestStore) ResolveEffectiveMode(_ context.Context, id string) (store.RootAuthority, error) {
	if id != s.sess.ID {
		return store.RootAuthority{}, store.ErrSessionNotFound
	}
	return store.RootAuthority{RootSessionID: s.sess.ID, Mode: s.sess.Mode}, nil
}

func (s *clearTestStore) WorkAreas(_ context.Context, rootID string) ([]scratch.WorkArea, error) {
	if rootID != "" && rootID != s.sess.ID {
		return nil, nil
	}
	return []scratch.WorkArea{{
		ID:            s.sess.ID,
		ScratchName:   s.name,
		RootSessionID: s.sess.ID,
		EffectiveMode: string(s.sess.Mode),
	}}, nil
}

func (s *clearTestStore) NameFor(_ context.Context, id string) (string, bool, error) {
	if id == s.sess.ID {
		return s.name, true, nil
	}
	return "", false, nil
}

func (s *clearTestStore) SessionFor(_ context.Context, name string) (string, bool, error) {
	if name == s.name {
		return s.sess.ID, true, nil
	}
	return "", false, nil
}

type clearTestSource struct{}

func (clearTestSource) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

func (clearTestSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{
		ID:     "pinned",
		Tables: map[string][][]any{"snapshot": {{int64(1), "pinned", "root", nil, int64(0)}}},
	}, nil
}

type clearTestEnv struct {
	t       *testing.T
	db      *db.Store
	reg     *project.SQLRegistry
	proj    *project.Project
	folders *scratch.Folders
	service *Service
	sess    *api.Session
	name    string
	mount   string
}

func newClearTestEnv(t *testing.T) *clearTestEnv {
	t.Helper()
	ctx := t.Context()
	db := testdbfixture.Open(t, "scope-clear.db")
	reg := project.NewSQLRegistry(db)
	rootDir := t.TempDir()
	proj, err := reg.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Repo"}},
	})
	testutil.FailErr(t, "create project", err)

	sess := api.Session{
		ID:            "chat-session",
		ProjectID:     proj.ID,
		OwnerPersonID: "person",
		AgentType:     "implementer",
		Mode:          api.SessionModeAgent,
	}
	st := &clearTestStore{sess: sess, name: "chat-area"}
	folders := scratch.New(t.TempDir())
	folders.BindNames(st)

	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
		ID:             toolprofiles.DefaultToolProfileID,
		Tools:          map[string]bool{"command": true},
		CommandEffects: toolcontract.AllCommandEffects(),
	}})
	service := New(st)
	service.SetProjects(reg)
	testutil.FailErr(t, "bind databases", service.BindDatabases(ctx, folders, boundary))
	t.Cleanup(func() { testutil.FailErr(t, "close databases", service.CloseDatabases()) })

	return &clearTestEnv{
		t:       t,
		db:      db,
		reg:     reg,
		proj:    proj,
		folders: folders,
		service: service,
		sess:    &st.sess,
		name:    st.name,
		mount:   t.TempDir(),
	}
}

func (e *clearTestEnv) runSQL(op, query string) (string, error) {
	e.t.Helper()
	ctx := e.t.Context()
	frame, err := e.service.DatabaseFrame(ctx, e.sess, toolprofiles.DefaultToolProfileID)
	if err != nil {
		return "", err
	}
	entry := frame.Entries()[0]
	broker, err := frame.StoredBroker(e.mount, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return clearTestSource{}, io.NopCloser(bytes.NewReader(nil)), nil
	})
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	_, err = shell.Run(ctx, shell.Invocation{
		OperationID: op,
		Broker:      broker,
		Args:        []string{filepath.Join(e.mount, entry.Name), query},
		Stdout:      &out,
		Budget:      clearTestSource{},
	})
	return strings.TrimSpace(out.String()), err
}

func TestReclaimKeepsDatabaseCreatedBetweenListAndClaim(t *testing.T) {
	e := newClearTestEnv(t)
	dirs, err := e.folders.Ensure(e.name)
	testutil.FailErr(t, "ensure scratch", err)
	if _, err := os.Stat(dirs.Database); !os.IsNotExist(err) {
		t.Fatalf("database directory already present: %v", err)
	}

	createdDuringHold := false
	kept, err := e.folders.Reclaim(t.Context(), func(id string) (func(), bool) {
		if id == e.sess.ID && !createdDuringHold {
			createdDuringHold = true
			_, sqlErr := e.runSQL("create-between", `BEGIN; CREATE TABLE notes AS SELECT 'first' AS body; COMMIT;`)
			testutil.FailErr(t, "create database between list and claim", sqlErr)
		}
		return func() {}, true
	})
	testutil.FailErr(t, "reclaim with unselected new database", err)
	if len(kept) != 0 {
		t.Fatalf("kept = %v, want empty", kept)
	}
	if _, err := os.Stat(dirs.Scratch); !os.IsNotExist(err) {
		t.Fatalf("scratch folder survived clear: %v", err)
	}
	if _, err := os.Stat(dirs.Database); err != nil {
		t.Fatalf("new database folder lost: %v", err)
	}

	_, err = e.runSQL("write-after", `INSERT INTO notes(body) VALUES ('second');`)
	testutil.FailErr(t, "subsequent command writes new database", err)
	got, err := e.runSQL("read-after", `SELECT body FROM notes ORDER BY body;`)
	testutil.FailErr(t, "subsequent command reads new database", err)
	if got != "first\nsecond" {
		t.Fatalf("notes = %q, want %q", got, "first\nsecond")
	}
}

func TestReclaimFinishesHalfRemovedDatabaseOnRetry(t *testing.T) {
	e := newClearTestEnv(t)
	dirs, err := e.folders.Ensure(e.name)
	testutil.FailErr(t, "ensure scratch", err)
	_, err = e.runSQL("seed", `BEGIN; CREATE TABLE notes AS SELECT 'old' AS body; COMMIT;`)
	testutil.FailErr(t, "seed database", err)

	// Make session-databases non-writable so RemoveTreeGuarded removes the
	// database files inside dirs.Database and then fails to unlink the folder.
	dbParent := filepath.Dir(dirs.Database)
	testutil.FailErr(t, "chmod database parent", os.Chmod(dbParent, 0o500))
	t.Cleanup(func() { _ = os.Chmod(dbParent, 0o700) })

	kept, err := e.folders.Reclaim(t.Context(), func(string) (func(), bool) { return func() {}, true })
	if err == nil || len(kept) != 1 || kept[0] != e.name {
		t.Fatalf("half-removed reclaim kept=%v err=%v, want error and kept [%s]", kept, err, e.name)
	}
	if _, err := os.Stat(dirs.Database); err != nil {
		t.Fatalf("database directory unexpectedly gone: %v", err)
	}
	if _, err := e.service.DatabaseFrame(t.Context(), e.sess, toolprofiles.DefaultToolProfileID); !errors.Is(err, errDatabasesClosed) {
		t.Fatalf("half-removed database frame err = %v, want errDatabasesClosed", err)
	}

	testutil.FailErr(t, "restore database parent perms", os.Chmod(dbParent, 0o700))
	kept, err = e.folders.Reclaim(t.Context(), func(string) (func(), bool) { return func() {}, true })
	testutil.FailErr(t, "retry reclaim after partial removal", err)
	if len(kept) != 0 {
		t.Fatalf("kept after retry = %v, want empty", kept)
	}
	if _, err := os.Stat(dirs.Database); !os.IsNotExist(err) {
		t.Fatalf("database folder survived retry: %v", err)
	}

	_, err = e.runSQL("fresh-write", `BEGIN; CREATE TABLE notes AS SELECT 'fresh' AS body; COMMIT;`)
	testutil.FailErr(t, "write after retry", err)
	got, err := e.runSQL("fresh-read", `SELECT body FROM notes;`)
	testutil.FailErr(t, "read after retry", err)
	if got != "fresh" {
		t.Fatalf("fresh notes = %q, want %q", got, "fresh")
	}
}

func TestReclaimRetriesFailedNamespaceReleaseWithoutFolder(t *testing.T) {
	e := newClearTestEnv(t)
	dirs, err := e.folders.Ensure(e.name)
	testutil.FailErr(t, "ensure scratch", err)
	_, err = e.runSQL("seed", `BEGIN; CREATE TABLE notes AS SELECT 'old' AS body; COMMIT;`)
	testutil.FailErr(t, "seed database", err)

	// Record durable namespace history in store_meta so ReleaseDatabaseNamespace
	// must execute a DELETE against store_meta.
	_, err = e.reg.AttachRoot(t.Context(), e.proj.ID, project.AttachRootParams{Path: t.TempDir(), Label: "Extra"})
	testutil.FailErr(t, "attach root to record history", err)

	_, err = e.db.ExecContext(t.Context(), `CREATE TRIGGER fail_release BEFORE DELETE ON store_meta BEGIN SELECT RAISE(ABORT, 'release blocked'); END;`)
	testutil.FailErr(t, "install failing trigger", err)
	t.Cleanup(func() { _, _ = e.db.ExecContext(context.Background(), `DROP TRIGGER IF EXISTS fail_release;`) })

	kept, err := e.folders.Reclaim(t.Context(), func(string) (func(), bool) { return func() {}, true })
	if err == nil || len(kept) != 1 || kept[0] != e.name {
		t.Fatalf("failed release reclaim kept=%v err=%v, want error and kept [%s]", kept, err, e.name)
	}
	if _, err := os.Stat(dirs.Database); !os.IsNotExist(err) {
		t.Fatalf("database folder still present after failed release: %v", err)
	}
	if _, err := e.service.DatabaseFrame(t.Context(), e.sess, toolprofiles.DefaultToolProfileID); !errors.Is(err, errDatabasesClosed) {
		t.Fatalf("blocked chat frame err = %v, want errDatabasesClosed", err)
	}

	_, err = e.db.ExecContext(t.Context(), `DROP TRIGGER fail_release;`)
	testutil.FailErr(t, "drop failing trigger", err)

	kept, err = e.folders.Reclaim(t.Context(), func(string) (func(), bool) { return func() {}, true })
	testutil.FailErr(t, "retry reclaim without folder", err)
	if len(kept) != 0 {
		t.Fatalf("kept after release retry = %v, want empty", kept)
	}

	_, err = e.runSQL("unblocked-write", `BEGIN; CREATE TABLE notes AS SELECT 'unblocked' AS body; COMMIT;`)
	testutil.FailErr(t, "write after unblocked release", err)
	got, err := e.runSQL("unblocked-read", `SELECT body FROM notes;`)
	testutil.FailErr(t, "read after unblocked release", err)
	if got != "unblocked" {
		t.Fatalf("notes = %q, want %q", got, "unblocked")
	}
}
