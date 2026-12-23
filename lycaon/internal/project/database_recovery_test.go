package project

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The persisted investigation never reads source in this restart control.
type promotionProbe struct{ held int64 }

func (*promotionProbe) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{}, errors.New("unexpected source read")
}

func (b *promotionProbe) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	if n <= 0 || n > 256<<20-b.held {
		return nil, errors.New("budget")
	}
	b.held += n
	return func() { b.held -= n }, nil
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
			return func(Root) (string, bool, bool) { return "actor", true, false }, nil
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
		in := shell.Invocation{Broker: broker, Args: []string{filepath.Join(mount, name), ""}, Budget: budget, AdmitWrite: func(context.Context, shell.Write) error { return nil }}
		return in, entry.Key, func() {
			testutil.FailErr(t, "close directory", dir.Close())
			if budget.held != 0 {
				t.Fatal("retained bytes", budget.held)
			}
		}
	}
	in, key, closeDraft := open(reg, "Draft.db")
	in.OperationID, in.Args[1] = "seed", "CREATE TABLE notes AS SELECT 'retained' AS note"
	result, err := shell.Run(ctx, in)
	testutil.FailErr(t, "seed investigation", err)
	if result.Status != 0 || len(result.Commits) != 1 {
		t.Fatalf("seed: %+v", result)
	}
	in.OperationID, in.Args[1] = "overlap", "INSERT INTO notes VALUES('late')"
	var promotion *Promotion
	in.AdmitWrite = func(ctx context.Context, _ shell.Write) error {
		var e error
		promotion, e = engine.Create(ctx, p.ID, dest, false)
		return e
	}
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
		var out bytes.Buffer
		in.OperationID, in.Args[1], in.Stdout = "recover", "SELECT note FROM notes", &out
		result, err := shell.Run(ctx, in)
		testutil.FailErr(t, "recover investigation", err)
		if result.Status != 0 || out.String() != "retained\n" {
			t.Fatalf("restart output %q result %+v", out.String(), result)
		}
		if _, err = in.Broker.Open(ctx, filepath.Join(mount, "Draft.db"), true); err == nil {
			t.Fatal("retired operand reopened")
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
