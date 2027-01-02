package workspace_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

type registry struct {
	sync.Mutex
	workspace.Inventory
}

func (r *registry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	r.Lock()
	defer r.Unlock()
	return fn(r.Inventory)
}

func newLedger(t *testing.T) *workspace.Ledger {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = db.Close() })
	l, err := workspace.OpenLedger(t.Context(), db)
	testutil.FailErr(t, "open ledger", err)
	return l
}

func captureWith(t *testing.T, l *workspace.Ledger, r *registry) *workspace.Frame {
	t.Helper()
	a, err := workspace.New(r, l, r.Scope)
	testutil.FailErr(t, "new", err)
	f, err := a.Capture(t.Context())
	testutil.FailErr(t, "capture", err)
	return f
}

func capture(t *testing.T, r *registry) *workspace.Frame {
	t.Helper()
	return captureWith(t, newLedger(t), r)
}

func roots(rs ...workspace.Root) *registry {
	return &registry{Inventory: workspace.Inventory{Scope: workspace.Scope{Project: "project", Session: "first", Actor: "reviewer"}, Roots: rs}}
}

func root(id, label string) workspace.Root {
	return workspace.Root{ID: id, Label: label, Authority: "v1", Visible: true}
}

func TestPromotionAndNamesake(t *testing.T) {
	l := newLedger(t)
	r := roots(root("a", "Draft"))
	draft := captureWith(t, l, r)
	initial := draft.Entries()[0]
	if initial.Name != "Draft.db" {
		t.Fatalf("draft=%v", initial)
	}
	r.Roots[0].Label = "SOC Tools"
	r.Roots[0].Authority = "moved"
	r.Generation++
	promoted := captureWith(t, l, r).Entries()[0]
	if promoted.Key != initial.Key || promoted.Name != "SOC Tools.db" {
		t.Fatalf("promotion=%v", promoted)
	}
	if err := draft.Guard(t.Context(), []string{initial.Key}, func() error { t.Fatal("stale commit"); return nil }); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("stale=%v", err)
	}
	r.Roots = nil
	r.Generation++
	if len(captureWith(t, l, r).Entries()) != 0 {
		t.Fatal("visible after detach")
	}
	r.Roots = []workspace.Root{root("b", "soc tools"), root("c", "Draft")}
	r.Generation++
	fresh := captureWith(t, l, r).Entries()
	for _, e := range fresh {
		if strings.EqualFold(e.Name, initial.Name) || strings.EqualFold(e.Name, promoted.Name) || e.Key == initial.Key {
			t.Fatalf("recycled identity: %v", e)
		}
	}
	if !slices.Equal(fresh, captureWith(t, l, r).Entries()) {
		t.Fatal("unstable on reopen")
	}
	r.Scope.Session = "new"
	if other := captureWith(t, l, r).Entries()[1]; other.Name != "Draft.db" || other.Key == initial.Key {
		t.Fatalf("session leak: %v", other)
	}
}

func TestGuardIsAtomicAndDependencySpecific(t *testing.T) {
	r := roots(root("a", "first"), root("b", "peer"), root("c", "third"))
	f := capture(t, r)
	first, peer := f.Entries()[0].Key, f.Entries()[1].Key
	r.Generation++
	r.Roots = []workspace.Root{r.Roots[1], r.Roots[0]}
	publishes := 0
	publish := func() error {
		if r.TryLock() {
			r.Unlock()
			t.Fatal("registry change could race publication")
		}
		publishes++
		return nil
	}
	if err := f.Guard(t.Context(), []string{first, peer, peer}, publish); err != nil {
		testutil.FailErr(t, "guard", err)
	}
	r.Roots[0].Visible = false
	if err := f.Guard(t.Context(), []string{first, peer}, publish); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("withdrawn permission=%v", err)
	}
	for _, keys := range [][]string{{first, "unknown"}, nil} {
		if err := f.Guard(t.Context(), keys, publish); !errors.Is(err, workspace.ErrUnavailable) {
			t.Fatalf("denial=%v", err)
		}
	}
	if err := f.Guard(t.Context(), []string{first}, publish); err != nil {
		testutil.FailErr(t, "guard", err)
	}
	r.Roots[1].Frozen = true
	if err := f.Guard(t.Context(), []string{first}, publish); !errors.Is(err, workspace.ErrBusy) {
		t.Fatalf("freeze=%v", err)
	}
	r.Roots[0].Visible = true
	moving := capture(t, r)
	if listed, err := moving.Visible(t.Context()); err != nil || !slices.Equal(listed[1:], moving.Entries()) || len(listed) != 3 {
		t.Fatalf("listed while a folder moves %+v: %v", listed, err)
	}
	r.Roots[1].Visible = false
	if listed, err := moving.Visible(t.Context()); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("listed a moving folder after it was taken away %+v: %v", listed, err)
	}
	r.Roots[1].Visible = true
	r.Roots[1].Frozen = false
	r.Roots[1].Authority = "other path"
	if err := f.Guard(t.Context(), []string{first}, publish); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("move=%v", err)
	}
	if publishes != 2 {
		t.Fatalf("published %d", publishes)
	}
}

func TestPortableNames(t *testing.T) {
	r := roots()
	for _, label := range []string{"$src dir", "100%", "a/b", "a\\b", "CON", "X.db", "你好", strings.Repeat("z", 400), "A", "a", "trail."} {
		r.Roots = append(r.Roots, root(label, label))
	}
	f := capture(t, r)
	seen := map[string]bool{}
	for _, e := range f.Entries() {
		n := strings.ToLower(e.Name)
		shell, basename, readOnly := f.Operand(e.RootID(), e.Label)
		if basename != e.Name || readOnly || shell != `"$`+f.Namespace()+"/"+strings.ReplaceAll(e.Name, "$", `\$`)+`"` {
			t.Fatalf("operand mismatch for %q: shell=%q basename=%q readOnly=%v", e.Label, shell, basename, readOnly)
		}
		if stale, leaked, _ := f.Operand(e.RootID(), e.Label+"-moved"); stale != "" || leaked != "" {
			t.Fatal("stale label rebound")
		}
		if len(n) > 255 || seen[n] || !strings.HasSuffix(n, ".db") || !filepath.IsLocal(n) || strings.ContainsAny(n, "/\\") || n == "con.db" {
			t.Fatal(n)
		}
		seen[n] = true
	}
}

type fakeSource struct{}

func (fakeSource) Load(context.Context, []string) (relation.Snapshot, error) {
	panic("no source loads at admission")
}

type closer func() error

func (c closer) Close() error { return c() }

func TestBrokerNeverAdoptsOrdinaryOrStalePaths(t *testing.T) {
	r := roots(root("a", "primary"), root("b", "peer"))
	dir, private := t.TempDir(), t.TempDir()
	d := workspace.NewDirectory(private, nil)
	defer d.Close()
	f, err := d.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture", err)
	pins := 0
	b, err := f.StoredBroker(dir, true, func(_ context.Context, key, id string) (relation.Source, io.Closer, error) {
		if id != "a" || key != f.Entries()[0].Key {
			t.Fatal("wrong lease")
		}
		pins++
		return fakeSource{}, closer(func() error { pins--; return nil }), nil
	})
	testutil.FailErr(t, "area", err)
	for _, bad := range []string{"primary.db", filepath.Join(private, "primary.db"), dir + "/../primary.db", "file:" + dir + "/primary.db", filepath.Join(dir, "missing.db")} {
		if _, err := b.Open(t.Context(), bad, true); err == nil {
			t.Fatal("opened", bad)
		}
	}
	path := filepath.Join(dir, "primary.db")
	lease, err := b.Open(t.Context(), path, true)
	testutil.FailErr(t, "open", err)
	if !lease.ReadOnly || pins != 1 {
		t.Fatal("missing private read pin")
	}
	if err := f.Authorize(t.Context(), f.Entries()[1].Key); err != nil {
		testutil.FailErr(t, "authorize", err)
	}
	r.Roots = nil
	if lease.Validate(t.Context()) == nil {
		t.Fatal("stale lease")
	}
	if _, err := b.Open(t.Context(), path, true); err == nil {
		t.Fatal("reopened retired lease")
	}
	first, repeated := lease.Close(), lease.Close()
	if first != nil || repeated != nil || pins != 0 {
		t.Fatal("lease cleanup")
	}
}

func TestLegacyNamespaceAndWorkerIsolation(t *testing.T) {
	r := roots(root("x", "DB"), root("h", "hidden"), root("d", ".dot"))
	r.Roots[1].Visible = false
	r.Roots[1].Variable = "db_2"
	l := newLedger(t)
	first := captureWith(t, l, r)
	if first.Namespace() != "db_3" || len(first.Entries()) != 2 || strings.HasPrefix(first.Entries()[1].Name, ".") {
		t.Fatal(first.Entries())
	}
	r.Generation++
	r.Roots = []workspace.Root{r.Roots[2], root("y", "db")}
	r.Scope.Actor = "new worker"
	next := captureWith(t, l, r)
	if next.Namespace() != first.Namespace() || next.Entries()[0].Key == first.Entries()[1].Key ||
		next.Entries()[0].Name != first.Entries()[1].Name || strings.EqualFold(next.Entries()[1].Name, first.Entries()[0].Name) {
		t.Fatalf("new worker retargeted namespace or root: %v", next.Entries())
	}
	r.Generation++
	r.Roots = append(r.Roots, root("z", "Db_3"))
	if err := next.Guard(t.Context(), []string{next.Entries()[0].Key}, func() error { t.Fatal("colliding namespace"); return nil }); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("unexpected area result: %v", err)
	}
}

func TestConcurrentRegistryChangeCannotSplitPublication(t *testing.T) {
	r := roots(root("main", "Draft"), root("peer", "peer"))
	f := capture(t, r)
	keys := []string{f.Entries()[0].Key, f.Entries()[1].Key}
	entered := make(chan struct{})
	observed := make(chan bool)
	done := make(chan struct{})
	go func() {
		defer close(done)
		<-entered
		// Model an attempted concurrent registry transaction without wall timing.
		got := r.TryLock()
		if got {
			r.Unlock()
		}
		observed <- got
		r.Lock()
		defer r.Unlock()
		// Rename away and back, and restore a temporary restriction. The final
		// spelling matches, but the committed authority epoch has changed.
		r.Roots[1].Authority = "v5"
		r.Generation += 4
	}()
	if err := f.Guard(t.Context(), keys, func() error {
		close(entered)
		if <-observed {
			t.Fatal("concurrent publication under the registry guard")
		}
		return nil
	}); err != nil {
		testutil.FailErr(t, "area", err)
	}
	<-done
	if err := f.Guard(t.Context(), keys, func() error { t.Fatal("stale authority reused"); return nil }); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("guard=%v", err)
	}
}

func TestDirectoryReservationSurvivesRestartAndRejectsRetiredAndReplacedBindings(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "session")
	if err := os.Mkdir(dir, 0700); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	reg := roots(workspace.Root{ID: "1", Label: "src", Variable: "src", Authority: "1", Visible: true})
	reg.Retired = map[string]struct{}{"DB": {}, "db_2": {}}
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	f, err := d.Capture(ctx, reg, reg.Scope)
	if err != nil || f.Namespace() != "db_3" {
		t.Fatalf("unexpected area result: %v", err)
	}
	ns, err := workspace.RestoreDirectory(ctx, dir, reg.Scope.Project, reg.Scope.Session)
	if err != nil || ns != "" {
		t.Fatal(ns, err)
	}
	key := f.Entries()[0].Key
	if err := os.Rename(dir, dir+".old"); err != nil {
		testutil.FailErr(t, "rename", err)
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		testutil.FailErr(t, "mkdir", err)
	}
	if err := f.Guard(ctx, []string{key}, func() error { t.Fatal("accepted replacement"); return nil }); !errors.Is(err, workspace.ErrUnreadable) {
		t.Fatalf("unexpected area result: %v", err)
	}
}

func TestActivationNeverReplacesExistingOrLostState(t *testing.T) {
	ctx := t.Context()
	r := roots(root("a", "src"))
	dir := t.TempDir()
	private := t.TempDir()
	operand := filepath.Join(dir, "src.db")
	open := func(disk bool) (*shell.Lease, error) {
		d := workspace.NewDirectory(private, nil)
		t.Cleanup(func() {
			if err := d.Close(); err != nil {
				t.Error(err)
			}
		})
		f, err := d.Capture(ctx, r, r.Scope)
		if err != nil {
			return nil, err
		}
		b, err := f.StoredBroker(dir, disk, func(context.Context, string, string) (relation.Source, io.Closer, error) {
			return fakeSource{}, closer(func() error { return nil }), nil
		})
		if err != nil {
			return nil, err
		}
		return b.Open(ctx, operand, false)
	}
	mem, err := open(false)
	if err != nil || !mem.Memory || !mem.New || !mem.ReadOnly || mem.Path != "" {
		t.Fatalf("unexpected area result: %v", err)
	}
	if err := mem.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	first, err := open(true)
	if err != nil || first.Memory || !first.New {
		t.Fatalf("unexpected area result: %v", err)
	}
	ns, err := workspace.RestoreDirectory(ctx, private, r.Scope.Project, r.Scope.Session)
	if err != nil || ns != "db" {
		t.Fatal(ns, err)
	}
	if _, err := open(true); !errors.Is(err, workspace.ErrBusy) {
		t.Fatalf("unexpected area result: %v", err)
	}
	if err := os.WriteFile(first.Path, []byte("unacknowledged"), 0600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if err := first.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	for range 2 {
		reader, err := open(false)
		if err != nil || !reader.Memory || !reader.New || !reader.ReadOnly || reader.Path != "" {
			t.Fatalf("read before the first writer finished: %+v %v", reader, err)
		}
		testutil.FailErr(t, "close reader", reader.Close())
	}
	retry, err := open(true)
	if err != nil || !retry.New || retry.Path != first.Path {
		t.Fatalf("unexpected area result: %v", err)
	}
	if err := retry.Initialized(ctx); err != nil {
		testutil.FailErr(t, "initialized", err)
	}
	if err := retry.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	ready, err := open(false)
	if err != nil || ready.New || ready.Memory || !ready.ReadOnly {
		t.Fatalf("unexpected area result: %v", err)
	}
	if err := ready.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	ledger := filepath.Join(private, "bindings.sqlite")
	before, err := os.ReadFile(ledger)
	testutil.FailErr(t, "read file", err)
	again, err := open(true)
	testutil.FailErr(t, "open", err)
	if err := again.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	after, err := os.ReadFile(ledger)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("open rewrote unchanged ledger", err)
	}
	r.Generation++
	updated, err := open(true)
	testutil.FailErr(t, "open", err)
	if err := updated.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	changed, err := os.ReadFile(ledger)
	if err != nil || bytes.Equal(before, changed) {
		t.Fatal("generation update was lost", err)
	}
	if err := os.Remove(first.Path); err != nil {
		testutil.FailErr(t, "remove", err)
	}
	for _, disk := range []bool{true, false} {
		if _, err := open(disk); shell.Kind(err) != shell.Recovery {
			t.Fatal("replaced missing workspace", err)
		}
	}
}

// The provider owns a frozen ordering, while a fresh capture follows the
// registry. A project generation number alone can neither grant nor deny access.
func TestFrameReorderAndStaleAuthority(t *testing.T) {
	l := newLedger(t)
	a, b, c := root("a", "One"), root("b", "Two"), root("c", "Three")
	a.Variable, b.Variable, c.Variable = "src", "docs", "lib"
	r := roots(a, b, c)
	r.Generation = 1
	f := captureWith(t, l, r)
	entries := f.Entries()
	all := []string{entries[0].Key, entries[1].Key, entries[2].Key}
	for _, order := range [][]int{{2, 1, 0}, {0, 2, 1}, {1, 0, 2}, {1, 2, 0}, {2, 0, 1}, {0, 1, 2}} {
		r.Generation++
		var want []workspace.Entry
		for i, n := range order {
			r.Roots[i] = []workspace.Root{a, b, c}[n]
			want = append(want, entries[n])
		}
		next := captureWith(t, l, r)
		visible, err := f.Visible(t.Context())
		if err != nil || len(visible) == 0 || !visible[0].Records() || !slices.Equal(visible[1:], entries) || !slices.Equal(next.Entries(), want) || f.Epoch() != 1 || next.Epoch() != r.Generation {
			t.Fatalf("order=%v frozen=%v next=%v err=%v", order, visible, next.Entries(), err)
		}
		if err := f.Guard(t.Context(), all, func() error { return nil }); err != nil {
			t.Fatalf("invalidated reorder %v: %v", order, err)
		}
	}
	for _, mutate := range []func(*workspace.Root){
		func(x *workspace.Root) { x.Label = "Renamed" }, func(x *workspace.Root) { x.Authority = "moved" },
		func(x *workspace.Root) { x.Variable = "other" }, func(x *workspace.Root) { x.ReadOnly = true },
		func(x *workspace.Root) { x.ID = "reattached" }, func(x *workspace.Root) { x.Visible = false },
	} {
		r.Generation++
		r.Roots[0] = a
		mutate(&r.Roots[0])
		if err := f.Guard(t.Context(), all, func() error { t.Fatal("stale delivery"); return nil }); err == nil {
			t.Fatal("accepted stale binding")
		}
		if err := f.Guard(t.Context(), all[1:], func() error { return nil }); err != nil {
			t.Fatalf("unrelated root blocked: %v", err)
		}
	}
	r.Roots[0] = a
	r.Namespace = "db_2"
	if err := f.Guard(t.Context(), all, func() error { t.Fatal("stale namespace"); return nil }); err == nil {
		t.Fatal("accepted reassigned namespace")
	}

	// A folder taken away (Visible=false) must not be listed by Visible(ctx),
	// whereas a frozen or unread folder remains listed.
	r.Namespace = ""
	r.Roots = []workspace.Root{a, b}
	r.Generation++
	fVisible := captureWith(t, l, r)
	r.Roots[0].Visible = false
	r.Generation++
	if listed, err := fVisible.Visible(t.Context()); err == nil {
		t.Fatalf("Visible listed a taken-away folder: %+v", listed)
	}
	r.Roots[0].Visible = true
	r.Roots[0].Unread = "permission denied"
	r.Generation++
	if listed, err := fVisible.Visible(t.Context()); err != nil || len(listed) != 3 {
		t.Fatalf("Visible failed for unread folder: listed=%+v err=%v", listed, err)
	}
}
