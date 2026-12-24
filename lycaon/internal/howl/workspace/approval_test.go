package workspace_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSingleDestructiveRetry(t *testing.T) {
	r := roots(root("one", "A"))
	d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private"), nil)
	t.Cleanup(func() { testutil.FailErr(t, "close approval directory", d.Close()) })
	ctx := t.Context()
	capture := func() *workspace.Frame {
		f, err := d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		return f
	}
	f := capture()
	e := f.Entries()[0]
	w := shell.Write{RootID: e.Key, SQL: "DELETE FROM work WHERE i=?", Digest: "typed digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]string{"work": "delete (filtered)"}, Parameters: map[string]any{"?": 1}, PriorRows: map[string]int64{"work": 10}}
	admit := func() error { return f.WriteGate(e, []string{"A.db"}).Admit(ctx, w) }
	if admit() == nil {
		t.Fatal("first write accepted")
	}
	pending, err := f.PendingWrites(ctx, e, 3, nil)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	c := pending[0]
	if _, err = f.DecideWrite(ctx, e, 4, c.ID, c.Digest, true, nil); err == nil {
		t.Fatal("stale generation")
	}
	if _, err = f.DecideWrite(ctx, e, 3, c.ID, c.Digest, true, nil); err != nil {
		testutil.FailErr(t, "decide write", err)
	}
	if f.WriteGate(e, []string{"different"}).Admit(ctx, w) == nil {
		t.Fatal("wrong command")
	}
	var wg sync.WaitGroup
	wins := make(chan bool, 8)
	for range 8 {
		wg.Go(func() { wins <- admit() == nil })
	}
	wg.Wait()
	close(wins)
	n := 0
	for accepted := range wins {
		if accepted {
			n++
		}
	}
	if n != 1 {
		t.Fatal("number of successful concurrent retries", n)
	}
	pending, err = f.PendingWrites(ctx, e, 3, nil)
	if err != nil || len(pending) != 2 {
		t.Fatal(pending, err)
	}
	for _, c := range pending {
		if _, err = f.DecideWrite(ctx, e, 3, c.ID, c.Digest, true, nil); err != nil {
			testutil.FailErr(t, "decide write", err)
		}
	}
	r.Roots[0].ReadOnly = true
	capture()
	r.Roots[0].ReadOnly = false
	f = capture()
	if admit() == nil {
		t.Fatal("old grant survived revocation")
	}
	pending, err = f.PendingWrites(ctx, e, 3, nil)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	testutil.FailErr(t, "retire pending write", d.Retire())
	c = pending[0]
	if _, err := f.DecideWrite(ctx, e, 3, c.ID, c.Digest, true, nil); err == nil {
		t.Fatal("granted pending write after authority retired")
	}
}

// An approval is used up by the change it was given for, and by nothing else.
func TestApprovalLastsUntilItsChangeHappens(t *testing.T) {
	r := roots(root("one", "A"), root("two", "B"))
	d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private"), nil)
	t.Cleanup(func() { testutil.FailErr(t, "close approval directory", d.Close()) })
	ctx := t.Context()
	f, err := d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture", err)
	first, second := f.Entries()[0], f.Entries()[1]
	remove := func(e workspace.Entry) shell.Write {
		return shell.Write{RootID: e.Key, Digest: "rows of " + e.Name, Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]string{"work": "update"}}
	}
	approve := func(e workspace.Entry) {
		t.Helper()
		pending, err := f.PendingWrites(ctx, e, 3, nil)
		if err != nil || len(pending) != 1 {
			t.Fatalf("waiting for %s: %+v, %v", e.Name, pending, err)
		}
		_, err = f.DecideWrite(ctx, e, 3, pending[0].ID, pending[0].Digest, true, nil)
		testutil.FailErr(t, "approve", err)
	}
	failure := errors.New("no space")
	for name, end := range map[string]struct {
		result shell.Result
		err    error
		used   bool
	}{
		"nothing was saved":        {err: failure},
		"nobody knows":             {err: &shell.IntentOutcomeError{State: "partial"}, used: true},
		"it was saved":             {result: shell.Result{Commits: []shell.Commit{{}}}, used: true},
		"it was saved, then ended": {result: shell.Result{Commits: []shell.Commit{{}}}, err: failure, used: true},
	} {
		admit := func(finish bool) error {
			gate := f.WriteGate(first, []string{name})
			err := gate.Admit(ctx, remove(first))
			if finish {
				gate.Finish(ctx, end.result, end.err)
			}
			return err
		}
		if admit(false) == nil {
			t.Fatalf("%s: rows were removed without approval", name)
		}
		approve(first)
		testutil.FailErr(t, name+": approved change", admit(true))
		if err := admit(false); (err != nil) != end.used {
			t.Errorf("%s: the approval is used=%t, want %t", name, err != nil, end.used)
		}
		if end.used {
			approve(first)
			testutil.FailErr(t, "use the last approval", admit(false))
		}
	}

	// A program that changes two databases saves neither when one is refused.
	program := f.StagedGate("program")
	if program.Admit(ctx, first, remove(first)) == nil {
		t.Fatal("a program removed rows without approval")
	}
	approve(first)
	program = f.StagedGate("program")
	testutil.FailErr(t, "approved database", program.Admit(ctx, first, remove(first)))
	if program.Admit(ctx, second, remove(second)) == nil {
		t.Fatal("the second database was admitted without approval")
	}
	program.Restore(ctx)
	approve(second)
	program = f.StagedGate("program")
	testutil.FailErr(t, "first database again", program.Admit(ctx, first, remove(first)))
	testutil.FailErr(t, "second database", program.Admit(ctx, second, remove(second)))
}

// peerRead is a memory budget that acts when a peer database is opened.
type peerRead func() error

func (r peerRead) Reserve(context.Context, string, int64) (func(), error) { return func() {}, r() }

func TestApprovalWaitsWhilePeerCannotBeRead(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "private")
	d := workspace.NewDirectory(dir, func() error { return os.Mkdir(dir, 0700) })
	defer func() { testutil.FailErr(t, "close approval directory", d.Close()) }()
	r := roots(root("one", "A"), root("two", "B"))
	frame, err := d.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture", err)
	e, p := frame.Entries()[0], frame.Entries()[1]
	advance := func(id, sql string) {
		t.Helper()
		in, err := frame.ReviewOperand(p, reviewBudget{}, true)
		testutil.FailErr(t, "peer operand", err)
		in.OperationID, in.Stdout = id, io.Discard
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		in.Args = append(in.Args, sql)
		_, err = shell.Run(t.Context(), in)
		testutil.FailErr(t, "write peer", err)
	}
	advance("seed", "CREATE TABLE imported(i)")
	w := shell.Write{RootID: e.Key, Digest: "digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]string{"work": "delete (filtered)"}, Peers: map[string]int64{p.Key: 1}}
	if frame.WriteGate(e, nil).Admit(t.Context(), w) == nil {
		t.Fatal("first write accepted")
	}
	pending, err := frame.PendingWrites(t.Context(), e, 3, reviewBudget{})
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	c := pending[0]
	for name, block := range map[string]func(*testing.T) (context.Context, relation.Budget, func()){
		"busy": func(t *testing.T) (context.Context, relation.Budget, func()) {
			db, err := sql.Open("sqlite", filepath.Join(dir, p.Key+".sqlite"))
			testutil.FailErr(t, "open peer", err)
			db.SetMaxOpenConns(1)
			_, err = db.ExecContext(t.Context(), "BEGIN EXCLUSIVE")
			testutil.FailErr(t, "lock peer", err)
			return t.Context(), reviewBudget{}, func() { testutil.FailErr(t, "unlock peer", db.Close()) }
		},
		"budget": func(t *testing.T) (context.Context, relation.Budget, func()) {
			return t.Context(), peerRead(func() error { return shell.ErrQuota }), func() {}
		},
		"canceled": func(t *testing.T) (context.Context, relation.Budget, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			return ctx, peerRead(func() error { cancel(); return nil }), cancel
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, budget, release := block(t)
			listed, listErr := frame.PendingWrites(ctx, e, 3, budget)
			_, decideErr := frame.DecideWrite(ctx, e, 3, c.ID, c.Digest, true, budget)
			release()
			if listErr == nil || len(listed) != 0 || decideErr == nil {
				t.Fatalf("unread peer: listed %v, %v; decided %v", listed, listErr, decideErr)
			}
			after, err := frame.PendingWrites(t.Context(), e, 3, reviewBudget{})
			if err != nil || len(after) != 1 || after[0].ID != c.ID {
				t.Fatal("approval lost after a failed read", after, err)
			}
		})
	}
	advance("later", "CREATE TABLE more(i)")
	if stale, err := frame.PendingWrites(t.Context(), e, 3, reviewBudget{}); err != nil || len(stale) != 0 {
		t.Fatal("approval outlived the peer it was reviewed with", stale, err)
	}
}

func TestReviewRequiresAccessToHistoricalPeer(t *testing.T) {
	r := roots(root("one", "A"), root("two", "B"))
	d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private"), nil)
	defer d.Close()
	ctx := t.Context()
	frame, err := d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture", err)
	e, p := frame.Entries()[0], frame.Entries()[1]
	w := shell.Write{RootID: e.Key, SQL: "DELETE FROM work WHERE i IN (SELECT i FROM imported)", Digest: "digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]string{"work": "delete (filtered)"}, Peers: map[string]int64{p.Key: -1}}
	gate := frame.WriteGate(e, nil)
	if gate.Admit(ctx, w) == nil || !gate.Challenged() {
		t.Fatal("missing challenge")
	}
	pending, err := frame.PendingWrites(ctx, e, 3, nil)
	if err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
	c := pending[0]
	r.Roots[1].Visible = false
	if pending, err := frame.PendingWrites(ctx, e, 3, nil); err != nil || len(pending) > 0 {
		t.Fatal("revealed dependency after revocation", pending, err)
	}
	if _, err = frame.DecideWrite(ctx, e, 3, c.ID, c.Digest, true, nil); err == nil {
		t.Fatal("authorized revoked dependency")
	}
	gate = frame.WriteGate(e, nil)
	if gate.Admit(ctx, w) == nil || gate.Challenged() {
		t.Fatal("reused or offered approval on revoked dependency")
	}
}

// TestApprovalSurvivesUnrelatedFolders crosses each change to the project's
// folders with whether the approved change depended on the folder it touched.
func TestApprovalSurvivesUnrelatedFolders(t *testing.T) {
	for name, c := range map[string]struct {
		change func(*registry)
		holds  bool
	}{
		"add a folder":             {func(r *registry) { r.Roots = append(r.Roots, root("four", "D")) }, true},
		"rename an unused folder":  {func(r *registry) { r.Roots[2].Label, r.Roots[2].Authority = "Z", "moved" }, true},
		"rename the changed root":  {func(r *registry) { r.Roots[0].Label, r.Roots[0].Authority = "Z", "moved" }, false},
		"rename a root it read":    {func(r *registry) { r.Roots[1].Label, r.Roots[1].Authority = "Z", "moved" }, false},
		"rename and rename back":   {func(r *registry) { r.Roots[0].Authority = "back again" }, false},
		"make the root read-only":  {func(r *registry) { r.Roots[0].ReadOnly = true }, false},
		"remove the root it read":  {func(r *registry) { r.Roots = append(r.Roots[:1], r.Roots[2]) }, false},
		"remove an unused folder":  {func(r *registry) { r.Roots = r.Roots[:2] }, true},
		"no change, same approval": {func(*registry) {}, true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			r := roots(root("one", "A"), root("two", "B"), root("three", "C"))
			d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private"), nil)
			defer d.Close()
			f, err := d.Capture(ctx, r, r.Scope)
			testutil.FailErr(t, "capture", err)
			e, peer := f.Entries()[0], f.Entries()[1]
			w := shell.Write{RootID: e.Key, Digest: "typed digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]string{"work": "delete (filtered)"}, Peers: map[string]int64{peer.Key: -1}}
			if f.WriteGate(e, nil).Admit(ctx, w) == nil {
				t.Fatal("unreviewed change admitted")
			}
			pending, err := f.PendingWrites(ctx, e, 3, nil)
			if err != nil || len(pending) != 1 {
				t.Fatal(pending, err)
			}
			_, err = f.DecideWrite(ctx, e, 3, pending[0].ID, pending[0].Digest, true, nil)
			testutil.FailErr(t, "approve", err)
			c.change(r)
			r.Generation++
			f, err = d.Capture(ctx, r, r.Scope)
			testutil.FailErr(t, "capture again", err)
			var again workspace.Entry
			for _, found := range f.Entries() {
				if found.Key == e.Key {
					again = found
				}
			}
			if err := f.WriteGate(again, nil).Admit(ctx, w); (err == nil) != c.holds {
				t.Fatalf("approval held=%v, want %v: %v", err == nil, c.holds, err)
			}
		})
	}
}
