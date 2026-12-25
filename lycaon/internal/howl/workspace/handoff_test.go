package workspace_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type owner struct{ held int64 }

func (o *owner) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if n <= 0 || o.held+n > 256<<20 {
		return nil, errors.New("budget")
	}
	o.held += n
	return func() { o.held -= n }, nil
}

type pairedRegistry struct{ *registry }

func (r pairedRegistry) WithPeer(ctx context.Context, other workspace.Registry, fn func(workspace.Inventory, workspace.Inventory) error) error {
	peer := other.(pairedRegistry)
	return r.WithInventory(ctx, func(a workspace.Inventory) error {
		return peer.WithInventory(ctx, func(b workspace.Inventory) error { return fn(a, b) })
	})
}

func always(_ context.Context, fn func() error) error { return fn() }

func TestWorkerHandoff(t *testing.T) {
	d := workspace.NewDirectory(t.TempDir(), nil)
	dir := t.TempDir()
	budget := new(owner)
	t.Cleanup(func() {
		if err := d.Close(); err != nil || budget.held != 0 {
			t.Errorf("holds=%d err=%v", budget.held, err)
		}
	})
	actor := func(id string) (shell.Invocation, string) {
		r := pairedRegistry{roots(root("root-A", "src"), root("root-B", "other"))}
		r.Scope.Actor = id
		r.Scope.Principal = id
		frame, err := d.Capture(t.Context(), r, r.Scope)
		testutil.FailErr(t, "capture", err)
		b, err := frame.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
			return fakeSource{}, closer(func() error { return nil }), nil
		})
		testutil.FailErr(t, "handoff", err)
		first := frame.Entries()[0]
		return shell.Invocation{Args: []string{filepath.Join(dir, first.Name)}, Broker: b, Budget: budget, AdmitWrite: func(context.Context, shell.Write) error { return nil }}, first.Key
	}
	parent, parentKey := actor("manager")
	child, childKey := actor("reviewer")
	outsider, _ := actor("unassigned")
	run := func(in shell.Invocation, id, q, want string) {
		t.Helper()
		var data bytes.Buffer
		in.OperationID = id
		in.Args = []string{in.Args[0], q}
		in.Stdout = &data
		r, err := shell.Run(t.Context(), in)
		if err != nil || r.Status != 0 || data.String() != want {
			t.Fatalf("%q %+v %v %q", id, r, err, data.String())
		}
	}
	run(parent, "seed", "BEGIN; CREATE TABLE tasks(k INTEGER PRIMARY KEY,v);INSERT INTO tasks VALUES(5,'pending');CREATE UNIQUE INDEX task_state ON tasks(v);COMMIT", "")
	// A stop of the chat waits for whoever holds its admission.
	var admission sync.RWMutex
	stopped := false
	admit := func(_ context.Context, fn func() error) error {
		admission.RLock()
		defer admission.RUnlock()
		if stopped {
			return workspace.ErrUnavailable
		}
		return fn()
	}
	guard := func(_ context.Context, fn func() error) error {
		if admission.TryLock() {
			admission.Unlock()
			t.Error("a check or the commit ran outside the chat's admission")
		}
		return fn()
	}
	fork := workspace.Assignment{ID: "task-A", Project: "project", SourceSession: "manager", DestinationSession: "reviewer", From: parentKey, To: childKey, Table: "tasks", Input: 1, Guard: guard, Admit: admit}
	child.OperationID = "branch"
	stopped = true
	if r, err := workspace.Handoff(t.Context(), parent, child, fork); !errors.Is(err, workspace.ErrUnavailable) || len(r.Commits) != 0 {
		t.Fatalf("copy during a stop: %+v %v", r, err)
	}
	stopped = false
	copying := child.AdmitWrite
	child.AdmitWrite = func(ctx context.Context, w shell.Write) error {
		// A whole stop fits between two checks of the copy.
		if !admission.TryLock() {
			return errors.New("the copy holds the chat's admission")
		}
		admission.Unlock()
		return copying(ctx, w)
	}
	if r, err := workspace.Handoff(t.Context(), parent, child, fork); err != nil || len(r.Commits) != 1 {
		t.Fatalf("fork %+v %v", r, err)
	}
	child.AdmitWrite = copying
	run(child, "notes", "BEGIN;UPDATE tasks SET v='done';CREATE TABLE notes AS SELECT k,v FROM tasks;COMMIT", "")
	run(parent, "unchanged", "SELECT k,v FROM tasks", "5|pending\n")
	run(outsider, "unseen", "SELECT count(*) FROM catalog.investigations", "0\n")
	parent.OperationID = "adopt"
	adopt := workspace.Assignment{ID: "task-A", Project: "project", SourceSession: "reviewer", DestinationSession: "manager", From: childKey, To: parentKey, Table: "notes", Input: 2, Output: 1, Guard: guard, Admit: admit}
	deny := func(src shell.Invocation, a workspace.Assignment) {
		t.Helper()
		if r, err := workspace.Handoff(t.Context(), src, parent, a); err == nil || len(r.Commits) != 0 {
			t.Fatalf("unguarded adoption %+v %v", r, err)
		}
	}
	deny(outsider, adopt)
	bad := adopt
	bad.Input--
	deny(child, bad)
	bad = adopt
	bad.Table = "tasks"
	deny(child, bad)
	bad = adopt
	bad.Guard = func(context.Context, func() error) error { return workspace.ErrStale }
	deny(child, bad)
	run(parent, "advance", "UPDATE tasks SET v='history'", "")
	deny(child, adopt)
	adopt.Output++
	r, err := workspace.Handoff(t.Context(), child, parent, adopt)
	if err != nil || len(r.Commits) != 1 || r.Commits[0].Generation != 3 {
		t.Fatalf("adoption %+v %v", r, err)
	}
	if r, err := workspace.Handoff(t.Context(), child, parent, adopt); shell.Kind(err) != shell.AlreadyPublished || len(r.Commits) != 1 {
		t.Fatalf("duplicate %+v %v", r, err)
	}
	parent.OperationID = "adopt_conflict"
	adopt.As = "forked tasks"
	adopt.Table = "tasks"
	adopt.Output = 3
	if r, err := workspace.Handoff(t.Context(), child, parent, adopt); err != nil || len(r.Commits) != 1 {
		t.Fatalf("adopt conflict %+v %v", r, err)
	}
	run(parent, "forked", `SELECT k,v FROM "forked tasks"`, "5|done\n")
	run(parent, "observed", "SELECT tasks.v,notes.v FROM tasks JOIN notes USING(k)", "history|done\n")
}
