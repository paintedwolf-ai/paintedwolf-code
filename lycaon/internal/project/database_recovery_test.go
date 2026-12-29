package project

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// promotionProbe serves source only while the investigation is saved. After the
// restart it must come from its own storage.
type promotionProbe struct {
	held  int64
	facts map[string][][]any
}

func (b *promotionProbe) Load(_ context.Context, names []string) (relation.Snapshot, error) {
	if b.facts == nil {
		return relation.Snapshot{}, errors.New("unexpected source read")
	}
	served := relation.Snapshot{ID: "pinned", Tables: map[string][][]any{}}
	for _, name := range names {
		served.Tables[name] = b.facts[name]
	}
	return served, nil
}

func (b *promotionProbe) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n < 0 || n > 256<<20-b.held {
		return nil, errors.New("budget")
	}
	b.held += n
	return func() { b.held -= n }, nil
}

type promoteAtReservation struct {
	shell.Broker
	promote func(context.Context) error
}

func (b promoteAtReservation) Open(ctx context.Context, path string, ro bool) (*shell.Lease, error) {
	lease, err := b.Broker.Open(ctx, path, ro)
	if err != nil {
		return nil, err
	}
	acquire := lease.Acquire
	lease.Acquire = func(ctx context.Context) (func(), error) {
		release, err := acquire(ctx)
		if err != nil {
			return nil, err
		}
		if err := b.promote(ctx); err != nil {
			release()
			return nil, err
		}
		return release, nil
	}
	return lease, nil
}

// Start the registry freeze after the SQL connection has prepared a write but
// before it can publish. Use the same post-commit restart as the project test.
func promoteDuringWrite(t *testing.T, reg *SQLRegistry, p *Project, engine *PromotionEngine, dest string) (*Promotion, func(*SQLRegistry)) {
	t.Helper()
	ctx := t.Context()
	scope := workspace.Scope{Project: p.ID, Session: "restart", Actor: "coordinator"}
	private, mount := t.TempDir(), t.TempDir()
	budget := new(promotionProbe)
	open := func(r *SQLRegistry, name string) (shell.Invocation, string, func()) {
		t.Helper()
		dir := workspace.NewDirectory(private, nil)
		view := r.DatabaseRegistry(scope, func(context.Context, *Project) (DatabaseRootView, error) {
			return func(Root) (string, bool, bool, error) { return "actor", true, false, nil }, nil
		})
		frame, err := dir.Capture(ctx, view, scope)
		testutil.FailErr(t, "capture", err)
		entry, err := frame.Lookup(name)
		testutil.FailErr(t, "lookup", err)
		if entry.RootID() != p.Roots[0].ID || len(frame.Entries()) != 1 {
			t.Fatal("root changed across recovery")
		}
		broker, err := frame.StoredBroker(mount, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
			return budget, io.NopCloser(bytes.NewReader(nil)), nil
		})
		testutil.FailErr(t, "broker", err)
		in := shell.Invocation{Broker: broker, Args: []string{filepath.Join(mount, name), ""}, Budget: budget}
		return in, entry.Key, func() {
			testutil.FailErr(t, "close directory", dir.Close())
			if budget.held != 0 {
				t.Fatal("retained bytes", budget.held)
			}
		}
	}
	in, key, closeDraft := open(reg, "Draft.db")
	saved := func(in shell.Invocation, op string) (string, shell.Result) {
		t.Helper()
		var out bytes.Buffer
		in.OperationID, in.Stdout = op, &out
		in.Args = []string{in.Args[0], `SELECT note FROM notes INDEXED BY by_note ORDER BY note; SELECT * FROM labelled;
 SELECT * FROM unseen; SELECT object_name,coverage FROM catalog.investigations ORDER BY object_name;`}
		result, err := shell.Run(ctx, in)
		testutil.FailErr(t, "read saved state", err)
		return out.String(), result
	}
	// The source reports no coverage, so what is saved from it stays partial.
	budget.facts = map[string][][]any{"snapshot": {{int64(1), "pinned", "root", nil, int64(0)}}}
	in.OperationID, in.Args[1] = "seed", `BEGIN;
 CREATE TABLE notes AS SELECT 'retained' AS note UNION ALL SELECT 'withdrawn';
 CREATE INDEX by_note ON notes(note);
 CREATE VIEW labelled AS SELECT 'label ' || note FROM notes;
 CREATE TABLE unseen AS SELECT NOT EXISTS(SELECT 1 FROM calls) AS absent;
 COMMIT;`
	result, err := shell.Run(ctx, in)
	testutil.FailErr(t, "seed investigation", err)
	if len(result.Commits) != 1 || !result.Commits[0].Partial {
		t.Fatalf("seed: %+v", result)
	}
	budget.facts = nil
	in.OperationID, in.Args[1] = "deletion", "DELETE FROM notes WHERE note='withdrawn'"
	result, err = shell.Run(ctx, in)
	testutil.FailErr(t, "write a deletion", err)
	if len(result.Commits) != 1 {
		t.Fatalf("deletion: %+v", result)
	}
	wantText, wantResult := saved(in, "before")
	wantGeneration := result.Commits[0].Generation
	if !strings.Contains(wantText, "partial") || !wantResult.IncompleteEvidence || wantGeneration != 2 {
		t.Fatalf("saved state %q %+v at generation %d", wantText, wantResult, wantGeneration)
	}
	in.OperationID, in.Args[1] = "overlap", "INSERT INTO notes VALUES('late')"
	var promotion *Promotion
	in.Broker = promoteAtReservation{in.Broker, func(ctx context.Context) error {
		var e error
		promotion, e = engine.Create(ctx, p.ID, dest, false)
		return e
	}}
	result, err = shell.Run(ctx, in)
	if promotion == nil || err == nil || len(result.Commits) != 0 {
		t.Fatalf("promotion race: %+v err=%v", result, err)
	}
	closeDraft()
	return promotion, func(r *SQLRegistry) {
		in, recovered, closeSaved := open(r, filepath.Base(dest)+".db")
		defer closeSaved()
		if recovered != key {
			t.Fatal("rebound the database to a new investigation")
		}
		text, result := saved(in, "recover")
		if text != wantText || !reflect.DeepEqual(result, wantResult) {
			t.Fatalf("restart changed the investigation:\n%q\n%+v\nwant:\n%q\n%+v", text, result, wantText, wantResult)
		}
		if _, err = in.Broker.Open(ctx, filepath.Join(mount, "Draft.db"), true); err == nil {
			t.Fatal("retired operand reopened")
		}
		in.OperationID, in.Args[1] = "after", "INSERT INTO notes VALUES('after')"
		next, err := shell.Run(ctx, in)
		if err != nil || len(next.Commits) != 1 || next.Commits[0].Generation != wantGeneration+1 {
			t.Fatalf("write after recovery: %+v %v", next, err)
		}
	}
}

func TestDatabaseLifecycleRecoveryAfterCommittedPromotion(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	store := filepath.Join(t.TempDir(), "store.db")
	conn := testdbfixture.OpenPath(t, store)
	reg := NewSQLRegistry(conn)
	p, err := reg.Create(ctx, CreateParams{Draft: true})
	testutil.FailErr(t, "draft", err)
	dest := t.TempDir()
	engine := NewPromotionEngine(reg, nil)
	promotion, check := promoteDuringWrite(t, reg, p, engine, dest)
	for _, step := range []func(context.Context, *Promotion) error{engine.stage, engine.install} {
		testutil.FailErr(t, "promote", step(ctx, promotion))
		promotion, err = reg.GetPromotion(ctx, p.ID)
		testutil.FailErr(t, "phase", err)
	}
	committed, err := engine.commit(ctx, promotion)
	testutil.FailErr(t, "commit registry", err)
	if committed.Promotion == nil || committed.Promotion.Phase != PromotionCommitted {
		t.Fatal("missed crash boundary")
	}
	testutil.FailErr(t, "close", conn.Close())
	conn = testdbfixture.OpenPath(t, store)
	reg = NewSQLRegistry(conn)
	after, err := NewPromotionEngine(reg, nil).Run(ctx, p.ID)
	testutil.FailErr(t, "recover", err)
	if after.Promotion != nil || after.IsDraft {
		t.Fatal("recovery incomplete")
	}
	check(reg)
}
