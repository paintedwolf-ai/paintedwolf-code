package sessionadmin

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type gapRegistry struct {
	inv workspace.Inventory
	err error
}

func (r *gapRegistry) WithInventory(ctx context.Context, fn func(workspace.Inventory) error) error {
	if r.err != nil {
		return r.err
	}
	return fn(r.inv)
}

// damage overwrites a private database in place, so only its content is wrong.
func damage(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	testutil.FailErr(t, "open private file", err)
	_, err = f.WriteAt(make([]byte, 100), 0)
	testutil.FailErr(t, "damage private file", errors.Join(err, f.Close()))
}

// The list keeps what it could read and accounts for every other database the
// caller may see. One it may not see is absent from entries and gaps alike,
// and a host that cannot decide returns an error instead of a shorter list.
func TestDatabaseListAccountsForEveryVisibleDatabase(t *testing.T) {
	const damaged, moving = 1, 2
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "session")
	d := workspace.NewDirectory(dir, func() error { return os.MkdirAll(dir, 0o700) })
	defer d.Close()
	reg := &gapRegistry{inv: workspace.Inventory{Scope: workspace.Scope{Project: "project", Session: "chat", Actor: "owner"}}}
	for _, name := range []string{"healthy", "damaged", "moving", "hidden"} {
		reg.inv.Roots = append(reg.inv.Roots, workspace.Root{ID: name, Label: name, Variable: name, Visible: name != "hidden", Authority: "one"})
	}
	budget, err := databaseBudget()
	testutil.FailErr(t, "budget", err)
	open := func() (*workspace.Frame, error) { return d.Capture(ctx, reg, reg.inv.Scope) }
	capture := func() *workspace.Frame {
		t.Helper()
		f, err := open()
		testutil.FailErr(t, "capture", err)
		return f
	}
	keys := map[string]string{}
	for _, e := range capture().Entries() {
		in, err := capture().ReviewOperand(e, budget, true)
		testutil.FailErr(t, "operand", err)
		in.Args, in.OperationID = append(in.Args, "CREATE TABLE kept(i)"), e.Name
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		_, err = shell.Run(ctx, in)
		testutil.FailErr(t, "seed "+e.Name, err)
		keys[e.RootID()] = e.Key
	}
	damage(t, filepath.Join(dir, keys["damaged"]+".sqlite"))
	reg.inv.Roots[moving].Frozen = true

	check := func(f *workspace.Frame, entries []string, gaps map[string]wire.DatabaseGap) {
		t.Helper()
		out, err := listDatabases(ctx, f, open, budget, databaseReviewer{decides: true})
		testutil.FailErr(t, "list", err)
		if len(out.Entries) != len(entries) || len(out.Coverage.Gaps) != len(gaps) {
			t.Fatalf("list = %+v, want entries %v gaps %v", out, entries, gaps)
		}
		for i, want := range entries {
			if row := out.Entries[i]; row.RootID != want || row.Generation == 0 {
				t.Fatalf("entry = %+v, want %s", row, want)
			}
		}
		for _, got := range out.Coverage.Gaps {
			want, ok := gaps[got.RootID]
			want.RootID, want.Label, want.Name = got.RootID, got.RootID, got.RootID+".db"
			if !ok || got != want {
				t.Fatalf("gap = %+v, want %+v", got, want)
			}
		}
	}
	database := func(reason wire.DatabaseGapReason) wire.DatabaseGap {
		return wire.DatabaseGap{Scope: wire.DatabaseGapScopeDatabase, Reason: reason}
	}
	f := capture()
	check(f, []string{"healthy"}, map[string]wire.DatabaseGap{"damaged": database(wire.DatabaseGapRecovery), "moving": database(wire.DatabaseGapBusy)})

	// Whether the caller may still use this folder's database is not known.
	reg.inv.Roots[moving].Frozen, reg.inv.Roots[moving].Unread = false, "input/output error"
	for _, seen := range []*workspace.Frame{f, capture()} {
		check(seen, []string{"healthy"}, map[string]wire.DatabaseGap{"damaged": database(wire.DatabaseGapRecovery), "moving": database(wire.DatabaseGapUnavailable)})
	}
	reg.inv.Roots[moving].Frozen, reg.inv.Roots[moving].Unread = true, ""

	reg.inv.Roots[damaged].Visible, reg.inv.Roots[moving].Visible = false, false
	check(f, []string{"healthy"}, nil)

	reg.inv.Roots[damaged].Visible, reg.inv.Roots[moving].Visible, reg.inv.Roots[moving].Frozen = true, true, false
	f = capture()
	reg.inv.Roots[moving].Authority = "two"

	ledger, err := sql.Open("sqlite", filepath.Join(dir, "bindings.sqlite"))
	testutil.FailErr(t, "open review ledger", err)
	_, err = ledger.ExecContext(ctx, "DROP TABLE reviews")
	testutil.FailErr(t, "drop reviews", errors.Join(err, ledger.Close()))
	check(f, []string{"healthy"}, map[string]wire.DatabaseGap{
		"healthy": {Scope: wire.DatabaseGapScopePlans, Reason: wire.DatabaseGapUnavailable},
		"damaged": database(wire.DatabaseGapRecovery),
		"moving":  database(wire.DatabaseGapChanged),
	})

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if out, err := listDatabases(canceled, f, open, budget, databaseReviewer{decides: true}); !errors.Is(err, context.Canceled) || len(out.Entries)+len(out.Coverage.Gaps) != 0 {
		t.Fatalf("canceled list = %+v, %v", out, err)
	}
	reg.err = errors.New("registry store failed")
	if out, err := listDatabases(ctx, f, open, budget, databaseReviewer{decides: true}); !errors.Is(err, reg.err) || len(out.Entries)+len(out.Coverage.Gaps) != 0 {
		t.Fatalf("list without a registry = %+v, %v", out, err)
	}
}

// A waiting approval that depends on another database does not vanish with it.
// The list says that approvals of the target could not all be read.
func TestDatabaseListKeepsAnApprovalWhosePeerCannotBeRead(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "session")
	d := workspace.NewDirectory(dir, func() error { return os.MkdirAll(dir, 0o700) })
	defer d.Close()
	reg := &gapRegistry{inv: workspace.Inventory{Scope: workspace.Scope{Project: "project", Session: "chat", Actor: "owner"}}}
	for _, name := range []string{"target", "peer"} {
		reg.inv.Roots = append(reg.inv.Roots, workspace.Root{ID: name, Label: name, Variable: name, Visible: true, Authority: "one"})
	}
	budget, err := databaseBudget()
	testutil.FailErr(t, "budget", err)
	open := func() (*workspace.Frame, error) { return d.Capture(ctx, reg, reg.inv.Scope) }
	f, err := open()
	testutil.FailErr(t, "capture", err)
	entries := map[string]workspace.Entry{}
	generations := map[string]int64{}
	for _, e := range f.Entries() {
		in, err := f.ReviewOperand(e, budget, true)
		testutil.FailErr(t, "operand", err)
		in.Args, in.OperationID = append(in.Args, "CREATE TABLE kept(i)"), e.Name
		in.AdmitWrite = func(context.Context, shell.Write) error { return nil }
		_, err = shell.Run(ctx, in)
		testutil.FailErr(t, "seed "+e.Name, err)
		in, err = f.ReviewOperand(e, budget, false)
		testutil.FailErr(t, "operand", err)
		meta, err := shell.Inspect(ctx, in)
		testutil.FailErr(t, "inspect", err)
		entries[e.RootID()], generations[e.RootID()] = e, meta.Generation
	}
	target, peer := entries["target"], entries["peer"]
	write := shell.Write{RootID: target.Key, SQL: "DELETE FROM kept", Digest: "delete", Generation: generations["target"], Objects: []string{"kept"}, Effects: map[string]schema.WriteEffect{"kept": schema.EffectDeleteAll}, Peers: map[string]int64{peer.Key: generations["peer"]}, Destructive: true}
	if err := f.WriteGate(target, nil, nil).Admit(ctx, write); err == nil {
		t.Fatal("a destructive write passed without a person")
	}
	list := func() wire.SessionDatabases {
		t.Helper()
		out, err := listDatabases(ctx, f, open, budget, databaseReviewer{decides: true})
		testutil.FailErr(t, "list", err)
		return out
	}
	if out := list(); len(out.Entries) != 2 || len(out.Entries[0].Plans)+len(out.Entries[1].Plans) != 1 || len(out.Coverage.Gaps) != 0 {
		t.Fatalf("prepared list = %+v", out)
	}
	damage(t, filepath.Join(dir, peer.Key+".sqlite"))
	want := map[string]wire.DatabaseGapScope{"target": wire.DatabaseGapScopePlans, "peer": wire.DatabaseGapScopeDatabase}
	out := list()
	for _, gap := range out.Coverage.Gaps {
		if want[gap.RootID] != gap.Scope {
			t.Errorf("gap = %+v", gap)
		}
		delete(want, gap.RootID)
	}
	if len(want) != 0 {
		t.Errorf("unreported %v in %+v", want, out)
	}
}

// When the caller's access changes again while the list is made, the host
// cannot tell which entries the caller may still see, so it gives no list.
func TestDatabaseListRefusesASecondAccessChange(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "session")
	d := workspace.NewDirectory(dir, func() error { return os.MkdirAll(dir, 0o700) })
	defer d.Close()
	reg := &gapRegistry{inv: workspace.Inventory{Scope: workspace.Scope{Project: "project", Session: "chat", Actor: "owner"}, Roots: []workspace.Root{{ID: "a", Label: "a", Variable: "a", Visible: true, Authority: "one"}}}}
	budget, err := databaseBudget()
	testutil.FailErr(t, "budget", err)
	f, err := d.Capture(ctx, reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	reg.inv.Roots[0].Authority = "two"
	again := func() (*workspace.Frame, error) { return nil, workspace.ErrStale }
	if out, err := listDatabases(ctx, f, again, budget, databaseReviewer{decides: true}); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("list = %+v, %v", out, err)
	}
}
