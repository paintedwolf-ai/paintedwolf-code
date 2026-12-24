package workspace_test

import (
	"context"
	"database/sql"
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
	w := shell.Write{RootID: e.Key, SQL: "DELETE FROM work WHERE i IN (SELECT i FROM imported)", Digest: "digest", Generation: 3, Destructive: true, Objects: []string{"work"}, Effects: map[string]schema.WriteEffect{"work": schema.EffectDeleteFiltered}, Peers: map[string]int64{p.Key: -1}}
	gate := frame.WriteGate(e, nil)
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
	gate = frame.WriteGate(e, nil)
	if err := gate.Admit(ctx, w); err == nil || shell.Kind(err) == shell.ReviewRequired {
		t.Fatal("reused or offered approval on revoked dependency")
	}
}
