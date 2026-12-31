package scope

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Recovery finds a worker's database in its chat's folder although no job of
// the worker runs any more.
func TestRecordRootsNeedNoRunningJob(t *testing.T) {
	folders := scratch.New(t.TempDir())
	folders.BindNames(namedChat{session: "root", name: "chat"})
	_, err := folders.Ensure("chat")
	testutil.FailErr(t, "session folder", err)
	service := New(&databaseAuthorityStore{authority: store.RootAuthority{RootSessionID: "root", Mode: api.SessionModeAgent}})
	service.databases = folders
	t.Cleanup(func() { testutil.FailErr(t, "close", service.CloseDatabases()) })
	name, err := folders.SessionName(t.Context(), "root")
	testutil.FailErr(t, "folder name", err)
	dir, err := folders.DatabasePath(name)
	testutil.FailErr(t, "database path", err)
	testutil.FailErr(t, "database folder", os.MkdirAll(dir, 0o700))
	if _, err := service.RecordRoots().HoldRoot(t.Context(), "worker", "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a database that is not in the folder: %v", err)
	}
}

// namedChat is one chat and the name of its folder.
type namedChat struct{ session, name string }

func (c namedChat) NameFor(_ context.Context, session string) (string, bool, error) {
	return c.name, session == c.session, nil
}

func (c namedChat) SessionFor(_ context.Context, name string) (string, bool, error) {
	return c.session, name == c.name, nil
}

func (c namedChat) WorkAreas(_ context.Context, _ string) ([]scratch.WorkArea, error) {
	return nil, nil
}
