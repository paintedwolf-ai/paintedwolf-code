package workspace_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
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
	w := shell.Write{RootID: e.Key, SQL: "DELETE FROM work WHERE i=?", Digest: "typed digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteFiltered}, Parameters: map[string]any{"?": 1}, PriorRows: map[string]int64{"work": 10}}
	admit := func() error { return f.WriteGate(e, []string{"A.db"}, nil).Admit(ctx, w) }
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
	if f.WriteGate(e, []string{"different"}, nil).Admit(ctx, w) == nil {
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
		return shell.Write{RootID: e.Key, Digest: "rows of " + e.Name, Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectUpdate}}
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
			gate := f.WriteGate(first, []string{name}, nil)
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
	w := shell.Write{RootID: e.Key, Digest: "digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteFiltered}, Peers: map[string]int64{p.Key: 1}}
	if frame.WriteGate(e, nil, nil).Admit(t.Context(), w) == nil {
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
	w := shell.Write{RootID: e.Key, SQL: "DELETE FROM work WHERE i IN (SELECT i FROM imported)", Digest: "digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteFiltered}, Peers: map[string]int64{p.Key: -1}}
	gate := frame.WriteGate(e, nil, nil)
	if err := gate.Admit(ctx, w); shell.Kind(err) != shell.ReviewRequired {
		t.Fatal("missing challenge", err)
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
	gate = frame.WriteGate(e, nil, nil)
	if err := gate.Admit(ctx, w); err == nil || shell.Kind(err) == shell.ReviewRequired {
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
			w := shell.Write{RootID: e.Key, Digest: "typed digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteFiltered}, Peers: map[string]int64{peer.Key: -1}}
			if f.WriteGate(e, nil, nil).Admit(ctx, w) == nil {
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
			if err := f.WriteGate(again, nil, nil).Admit(ctx, w); (err == nil) != c.holds {
				t.Fatalf("approval held=%v, want %v: %v", err == nil, c.holds, err)
			}
		})
	}
}

// An approval covers one saved change. Whatever stops a run before it saves
// anything, the approval is still there for the retry.
func TestApprovalLastsUntilTheChangeIsSaved(t *testing.T) {
	for name, tc := range map[string]struct {
		saved bool
		err   error
	}{
		"saved":     {saved: true},
		"undone":    {},
		"busy":      {err: workspace.ErrBusy},
		"denied":    {err: shell.Classify(shell.ReviewDenied, errors.New("a later change needs review"))},
		"uncertain": {saved: true, err: shell.Classify(shell.Uncertain, errors.New("commit"))},
	} {
		t.Run(name, func(t *testing.T) {
			f, e, w := reviewed(t)
			if err := f.WriteGate(e, nil, nil).Admit(t.Context(), w); err == nil {
				t.Fatal("unreviewed change")
			}
			pending, err := f.PendingWrites(t.Context(), e, w.Generation, nil)
			testutil.FailErr(t, "pending", err)
			_, err = f.DecideWrite(t.Context(), e, w.Generation, pending[0].ID, pending[0].Digest, true, nil)
			testutil.FailErr(t, "approve", err)
			gate := f.WriteGate(e, nil, nil)
			testutil.FailErr(t, "approved change", gate.Admit(t.Context(), w))
			var result shell.Result
			if tc.saved && tc.err == nil {
				result.Commits = append(result.Commits, shell.Commit{Generation: w.Generation + 1})
			}
			gate.Finish(t.Context(), result, tc.err)
			if err := f.WriteGate(e, nil, nil).Admit(t.Context(), w); (err == nil) == tc.saved {
				t.Fatalf("retry after %s: %v", name, err)
			}
		})
	}
}

// A change that a person can still decide never disappears to make room.
// Changes to an earlier generation can no longer happen, so they do.
func TestWaitingChangesKeepTheirPlace(t *testing.T) {
	f, e, w := reviewed(t)
	var full error
	asked := 0
	for ; asked < 1000; asked++ {
		w.Digest = fmt.Sprint(asked)
		if full = f.WriteGate(e, nil, nil).Admit(t.Context(), w); shell.Kind(full) == shell.ReviewsFull {
			break
		}
	}
	pending, err := f.PendingWrites(t.Context(), e, w.Generation, nil)
	if err != nil || asked == 0 || shell.Kind(full) != shell.ReviewsFull || len(pending) != asked {
		t.Fatalf("%d of %d changes wait: %v", len(pending), asked, err)
	}
	w.Generation++
	if err := f.WriteGate(e, nil, nil).Admit(t.Context(), w); shell.Kind(err) == shell.ReviewsFull {
		t.Fatalf("a run after the full list: %v", err)
	}
	if pending, err = f.PendingWrites(t.Context(), e, w.Generation, nil); err != nil || len(pending) != 1 {
		t.Fatal(pending, err)
	}
}

// While a chat may not write, what it asked a person stays asked. An approval
// given before does not survive that.
func TestWaitingChangesOutlastReadOnlyAccess(t *testing.T) {
	ctx := t.Context()
	r := roots(root("one", "A"))
	d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private"), nil)
	defer func() { testutil.FailErr(t, "close", d.Close()) }()
	open := func(readOnly bool) (*workspace.Frame, workspace.Entry) {
		t.Helper()
		r.Roots[0].ReadOnly = readOnly
		f, err := d.Capture(ctx, r, r.Scope)
		testutil.FailErr(t, "capture", err)
		return f, f.Entries()[0]
	}
	f, e := open(false)
	w := shell.Write{RootID: e.Key, SQL: "DELETE FROM work", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteAll}}
	for _, digest := range []string{"approved", "waiting"} {
		w.Digest = digest
		if err := f.WriteGate(e, nil, nil).Admit(ctx, w); shell.Kind(err) != shell.ReviewRequired {
			t.Fatal(digest, err)
		}
	}
	pending, err := f.PendingWrites(ctx, e, w.Generation, nil)
	if err != nil || len(pending) != 2 {
		t.Fatal(pending, err)
	}
	_, err = f.DecideWrite(ctx, e, w.Generation, pending[0].ID, pending[0].Digest, true, nil)
	testutil.FailErr(t, "approve", err)
	f, e = open(true)
	if items, err := f.PendingWrites(ctx, e, w.Generation, nil); err == nil {
		t.Fatalf("a chat that may not write is asked about %v", items)
	}
	f, e = open(false)
	after, err := f.PendingWrites(ctx, e, w.Generation, nil)
	if err != nil || len(after) != 1 || after[0].ID != pending[1].ID {
		t.Fatalf("after the change back: %v, %v", after, err)
	}
	w.Digest = "approved"
	if err := f.WriteGate(e, nil, nil).Admit(ctx, w); shell.Kind(err) != shell.ReviewRequired {
		t.Fatalf("an approval outlived the right to write: %v", err)
	}
}

// Changes that can no longer happen, because another database they depend on
// moved on, make room before a run is told that the list is full.
func TestOutdatedChangesMakeRoom(t *testing.T) {
	ctx := t.Context()
	r := roots(root("one", "A"), root("two", "B"))
	d := workspace.NewDirectory(t.TempDir(), nil)
	defer func() { testutil.FailErr(t, "close", d.Close()) }()
	f, err := d.Capture(ctx, r, r.Scope)
	testutil.FailErr(t, "capture", err)
	e, p := f.Entries()[0], f.Entries()[1]
	advance := func(id, text string) {
		t.Helper()
		in, err := f.ReviewOperand(p, reviewBudget{}, true)
		testutil.FailErr(t, "peer operand", err)
		in.OperationID, in.Stdout, in.Args = id, io.Discard, append(in.Args, text)
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		_, err = shell.Run(ctx, in)
		testutil.FailErr(t, "write peer", err)
	}
	advance("seed", "CREATE TABLE imported(i)")
	w := shell.Write{RootID: e.Key, Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteFiltered}, Peers: map[string]int64{p.Key: 1}}
	ask := func(name string) error {
		w.Digest = name
		return f.WriteGate(e, nil, reviewBudget{}).Admit(ctx, w)
	}
	for asked := 0; shell.Kind(ask(fmt.Sprint(asked))) != shell.ReviewsFull; asked++ {
		if asked == 1000 {
			t.Fatal("the list never fills")
		}
	}
	advance("later", "CREATE TABLE more(i)")
	w.Peers[p.Key] = 2
	if err := ask("next"); shell.Kind(err) != shell.ReviewRequired {
		t.Fatalf("a run after the outdated changes: %v", err)
	}
	pending, err := f.PendingWrites(ctx, e, w.Generation, reviewBudget{})
	if err != nil || len(pending) != 1 {
		t.Fatalf("%d changes wait, %v", len(pending), err)
	}
}

func reviewed(t *testing.T) (*workspace.Frame, workspace.Entry, shell.Write) {
	t.Helper()
	r := roots(root("one", "A"))
	d := workspace.NewDirectory(filepath.Join(t.TempDir(), "private"), nil)
	t.Cleanup(func() { testutil.FailErr(t, "close", d.Close()) })
	f, err := d.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture", err)
	e := f.Entries()[0]
	return f, e, shell.Write{RootID: e.Key, SQL: "DELETE FROM work", Digest: "digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteAll}}
}
