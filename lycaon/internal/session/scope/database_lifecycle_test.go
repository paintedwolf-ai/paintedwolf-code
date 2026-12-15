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
	"github.com/lycaon/lycaon/internal/testutil"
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
