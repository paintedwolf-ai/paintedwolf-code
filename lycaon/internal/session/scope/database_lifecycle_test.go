package scope

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type lifecycleInventory struct{ workspace.Inventory }

func (r lifecycleInventory) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	return fn(r.Inventory)
}

func TestDatabaseSessionAndHostLifetime(t *testing.T) {
	ctx := t.Context()
	service := New(nil)
	t.Cleanup(func() { testutil.FailErr(t, "repeat host close", service.CloseDatabases()) })
	dir := filepath.Join(t.TempDir(), "private")
	scope := workspace.Scope{Project: "project", Session: "chat", Actor: "owner"}
	inventory := lifecycleInventory{workspace.Inventory{Scope: scope, Generation: 1, Roots: []workspace.Root{{ID: "initial", Label: "Draft", Authority: "one", Visible: true, ReadOnly: true}}}}
	views := &service.databaseViews
	capture := func() (*workspace.Directory, *workspace.Frame) {
		d := views.get("parent", "chat", dir, nil)
		if d == nil {
			t.Fatal("directory missing")
		}
		f, err := d.Capture(ctx, inventory, scope)
		testutil.FailErr(t, "capture", err)
		return d, f
	}
	original, frame := capture()
	key := frame.Entries()[0].Key
	testutil.FailErr(t, "child disposal", service.DisposeDatabases(ctx, "child"))
	testutil.FailErr(t, "parent still live", frame.Guard(ctx, []string{key}, func() error { return nil }))
	if views.get("unrelated", "chat", dir, nil) != nil {
		t.Fatal("changed session inherited another directory")
	}
	testutil.FailErr(t, "dispose with held lease", frame.Guard(ctx, []string{key}, func() error {
		testutil.FailErr(t, "dispose", service.DisposeDatabases(ctx, "parent"))
		if unlock, err := views.clear(ctx, "chat", nil); unlock != nil || !errors.Is(err, workspace.ErrBusy) {
			t.Fatalf("pending release authorized clear: %v", err)
		}
		if views.get("parent", "chat", dir, nil) != nil {
			t.Fatal("pending release replaced owner")
		}
		return nil
	}))
	if _, err := original.Capture(ctx, inventory, scope); !errors.Is(err, workspace.ErrUnavailable) {
		t.Fatalf("retired capture: %v", err)
	}
	if err := frame.Guard(ctx, []string{key}, func() error { t.Fatal("retired frame published"); return nil }); err == nil {
		t.Fatal("stale frame remained usable")
	}
	inventory.Changes = []workspace.NameChange{{ID: "initial", Label: "Draft", Generation: 1, Detached: true}}
	inventory.Generation = 2
	inventory.Roots[0].ID = "replacement"
	replacement, current := capture()
	entry := current.Entries()[0]
	if original == replacement || entry.Key == key || entry.Name == "Draft.db" {
		t.Fatalf("retargeted retired name: %+v", entry)
	}
	// Record each opened owner, not a sampled process-wide goroutine count.
	dirs := []*workspace.Directory{replacement}
	for i := range 24 {
		id := fmt.Sprintf("other%d", i)
		d := views.get(id, id, filepath.Join(filepath.Dir(dir), id), nil)
		inv := inventory
		inv.Scope.Session = id
		_, err := d.Capture(ctx, inv, inv.Scope)
		testutil.FailErr(t, "open sibling", err)
		dirs = append(dirs, d)
	}
	testutil.FailErr(t, "issued parent frame", current.Guard(ctx, []string{entry.Key}, func() error { return nil }))
	var group sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		group.Go(func() { errs <- service.CloseDatabases() })
	}
	group.Wait()
	close(errs)
	for err := range errs {
		testutil.FailErr(t, "close views", err)
	}
	if views.get("parent", "chat", dir, nil) != nil || len(views.views) != 0 {
		t.Fatal("shutdown retained or reacquired views")
	}
	for _, d := range dirs {
		if _, err := d.Capture(ctx, inventory, scope); !errors.Is(err, workspace.ErrUnavailable) {
			t.Fatalf("capture after shutdown: %v", err)
		}
	}
	files, err := os.ReadDir(filepath.Dir(dir))
	testutil.FailErr(t, "read state", err)
	if len(files) != 0 {
		t.Fatalf("read-only lifecycle created %d entries", len(files))
	}
}

type databaseAuthorityStore struct {
	Store
	root      api.Session
	authority store.RootAuthority
	err       error
	// job is the error of the read of the worker's job.
	job error
}

func (s *databaseAuthorityStore) Get(_ context.Context, id string) (*api.Session, error) {
	if id != s.root.ID {
		return nil, store.ErrSessionNotFound
	}
	return &s.root, nil
}
func (s *databaseAuthorityStore) ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error) {
	return s.authority, s.err
}
func (s *databaseAuthorityStore) DatabaseAssignment(context.Context, string, string, string, string) (string, int64, api.WorkerStatus, error) {
	return "job", 1, api.WorkerStatusRunning, s.job
}

// Only a worker without an active job of its own is told so. A failed read stays one.
func TestDatabaseAssignmentTellsNoJobFromAFailedRead(t *testing.T) {
	failed := errors.New("read failed")
	worker := api.Session{ID: "worker", ProjectID: "project", ParentSessionID: "root", RootSessionID: "root", OwnerPersonID: "owner", Mode: api.SessionModeAgent}
	for name, tc := range map[string]struct {
		job, root error
		runs      string
		want      error
	}{
		"active job":           {},
		"active job, bound":    {runs: "job"},
		"no active job":        {job: workercontext.ErrNoAssignment, want: workercontext.ErrNoAssignment},
		"another job's run":    {runs: "replaced", want: workercontext.ErrNoAssignment},
		"job unreadable":       {job: failed, want: failed},
		"job and run unlike":   {job: failed, runs: "replaced", want: failed},
		"root mode unreadable": {root: failed, job: workercontext.ErrNoAssignment, want: failed},
	} {
		t.Run(name, func(t *testing.T) {
			source := &databaseAuthorityStore{
				root:      api.Session{ID: "root", ProjectID: "project", OwnerPersonID: "owner", Mode: api.SessionModeAgent},
				authority: store.RootAuthority{RootSessionID: "root", Mode: api.SessionModeAgent},
				err:       tc.root, job: tc.job,
			}
			service := New(source)
			service.BindDatabaseWorkers(source)
			_, err := service.databaseAssignment(workercontext.WithJob(t.Context(), tc.runs), &worker, "")
			if !errors.Is(err, tc.want) {
				t.Errorf("got %v, want %v", err, tc.want)
			}
		})
	}
}

func TestDatabaseAssignmentRequiresVerifiedRootAuthority(t *testing.T) {
	worker := api.Session{ID: "worker", ProjectID: "project", ParentSessionID: "intermediate", OwnerPersonID: "owner", Mode: api.SessionModeAgent}
	source := &databaseAuthorityStore{}
	service := New(source)
	service.BindDatabaseWorkers(source)
	resolve := func() databaseAssignment {
		t.Helper()
		worker.Mode, worker.RootSessionID = source.root.Mode, source.root.ID
		source.authority = store.RootAuthority{RootSessionID: source.root.ID, Mode: source.root.Mode}
		got, err := service.databaseAssignment(t.Context(), &worker, "")
		if err != nil || got.owner != source.root.ID || got.mode != source.root.Mode {
			t.Fatalf("lost verified owner %+v", got)
		}
		return got
	}
	source.root = api.Session{ID: "root", ProjectID: "project", OwnerPersonID: "owner", Mode: api.SessionModeAsk}
	first := resolve()
	source.root.ID = "other"
	if first == resolve() {
		t.Fatal("root turnover retained the same assignment")
	}
	source.root.Mode = api.SessionModeAgent
	last := resolve()
	if first.mode == last.mode {
		t.Fatal("root Ask ceiling did not change")
	}
	for _, change := range []func(*databaseAuthorityStore){
		func(s *databaseAuthorityStore) { s.err = store.ErrSessionModeUnavailable },
		func(s *databaseAuthorityStore) { s.authority.Mode = "" },
		func(s *databaseAuthorityStore) { s.authority.Mode = "unknown" },
		func(s *databaseAuthorityStore) { s.authority.RootSessionID = "" },
		func(s *databaseAuthorityStore) { s.root.OwnerPersonID = "foreign" },
		func(s *databaseAuthorityStore) { s.root.ProjectID = "other" },
		func(s *databaseAuthorityStore) { s.root.ParentSessionID = "not-root" },
		func(s *databaseAuthorityStore) { s.root.Mode = api.SessionModeAsk },
	} {
		invalid := *source
		change(&invalid)
		s := New(&invalid)
		s.BindDatabaseWorkers(&invalid)
		if _, err := s.databaseAssignment(t.Context(), &worker, ""); err == nil {
			t.Fatal("inconsistent or unavailable root admitted")
		}
	}
}
