package project_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

func databases(t *testing.T, r *project.SQLRegistry, id string) *workspace.Area {
	t.Helper()
	ctx := t.Context()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "ledger.db"))
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = db.Close() })
	l, err := workspace.OpenLedger(ctx, db)
	testutil.FailErr(t, "catalog", err)
	scope := workspace.Scope{Project: id, Session: "session", Actor: "coordinator"}
	reg := r.DatabaseRegistry(scope, func(context.Context, *project.Project) (project.DatabaseRootView, error) {
		return func(project.Root) (string, bool, bool, error) { return "view", true, false, nil }, nil
	})
	a, err := workspace.New(reg, l, scope)
	testutil.FailErr(t, "area", err)
	return a
}

func TestDatabaseAreaTracksPromotionAndFreeze(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	ctx := t.Context()
	store := testdbfixture.Open(t, "project.db")
	r := project.NewSQLRegistry(store)
	p, err := r.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create", err)
	a := databases(t, r, p.ID)
	old, err := a.Capture(ctx)
	testutil.FailErr(t, "draft", err)
	entry, err := old.Lookup("Draft.db")
	testutil.FailErr(t, "entry", err)
	engine := project.NewPromotionEngine(r, nil)
	dest := filepath.Join(t.TempDir(), "New folder")
	testutil.FailErr(t, "destination", os.Mkdir(dest, 0700))
	_, err = engine.Create(ctx, p.ID, dest, false)
	testutil.FailErr(t, "promotion", err)
	if err := old.Guard(ctx, []string{entry.Key}, func() error { t.Fatal("published during promotion"); return nil }); !errors.Is(err, workspace.ErrBusy) {
		t.Fatalf("freeze: %v", err)
	}
	_, err = engine.Run(ctx, p.ID)
	testutil.FailErr(t, "commit", err)
	now, err := a.Capture(ctx)
	testutil.FailErr(t, "new frame", err)
	next, err := now.Lookup("New folder.db")
	testutil.FailErr(t, "renamed", err)
	if next.Key != entry.Key {
		t.Fatal("investigation did not follow root")
	}
	if _, err := now.Lookup(entry.Name); err == nil {
		t.Fatal("stale spelling")
	}
	if err := old.Guard(ctx, []string{entry.Key}, func() error { t.Fatal("published after move"); return nil }); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("move: %v", err)
	}
}

func TestDatabaseAreaProtectsExistingVariablesAndReservations(t *testing.T) {
	ctx := t.Context()
	r := project.NewSQLRegistry(testdbfixture.Open(t, "project.db"))
	p, err := r.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "db"}, {Path: t.TempDir(), Label: "DB 2"}}})
	testutil.FailErr(t, "legacy roots", err)
	a := databases(t, r, p.ID)
	f, err := a.Capture(ctx)
	testutil.FailErr(t, "capture", err)
	if f.Namespace() != "db_3" {
		t.Fatal(f.Namespace())
	}
	conflict := "DB_3"
	if _, err := r.AttachRoot(ctx, p.ID, project.AttachRootParams{Path: t.TempDir(), Label: conflict}); !errors.Is(err, project.ErrReservedRootLabel) {
		t.Fatalf("attach: %v", err)
	}
	if _, err := r.PatchRoot(ctx, p.ID, p.Roots[0].ID, project.PatchRootParams{Label: &conflict}); !errors.Is(err, project.ErrReservedRootLabel) {
		t.Fatalf("rename: %v", err)
	}
	dir := filepath.Join(t.TempDir(), conflict)
	testutil.FailErr(t, "new path", os.Mkdir(dir, 0700))
	change, err := r.AttachRoot(ctx, p.ID, project.AttachRootParams{Path: dir})
	testutil.FailErr(t, "automatic label", err)
	if strings.EqualFold(change.Added.Label, conflict) || change.Added.Variable == f.Namespace() {
		t.Fatal("reserved namespace shadowed")
	}
	old := f.Entries()[0]
	if err := f.Guard(ctx, []string{old.Key}, func() error { return nil }); err != nil {
		testutil.FailErr(t, "f.Guard failed", err)
	}
	for _, name := range []string{"away", old.Label} {
		_, err := r.PatchRoot(ctx, p.ID, p.Roots[0].ID, project.PatchRootParams{Label: &name})
		testutil.FailErr(t, "rename", err)
	}
	if err := f.Guard(ctx, []string{old.Key}, func() error { t.Fatal("reused old spelling"); return nil }); !errors.Is(err, workspace.ErrStale) {
		t.Fatalf("unchanged spelling accepted a retired binding: %v", err)
	}
}

func TestDatabaseLifecycleSurvivesReadOnlyRestart(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "project.db")
	r := project.NewSQLRegistry(store)
	p, err := r.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "db"}, {Path: t.TempDir(), Label: "lib"}}})
	testutil.FailErr(t, "create project", err)
	testdbseed.InsertSession(t, store, "chat", p.ID)
	_, err = store.ExecContext(ctx, "UPDATE sessions SET scratch_name='abcdefghij' WHERE id='chat'")
	testutil.FailErr(t, "assign name", err)
	restart := func() {
		r = project.NewSQLRegistry(store)
		testutil.FailErr(t, "restore", r.RestoreDatabaseSessions(ctx))
	}
	dir := filepath.Join(t.TempDir(), "unstored")
	capture := func() *workspace.Frame {
		scope := workspace.Scope{Project: p.ID, Session: "abcdefghij", Actor: "read-only"}
		d := workspace.NewDirectory(dir, nil)
		t.Cleanup(func() { _ = d.Close() })
		frame, err := d.Capture(ctx, r.DatabaseRegistry(scope, func(context.Context, *project.Project) (project.DatabaseRootView, error) {
			return func(project.Root) (string, bool, bool, error) { return "scope", true, true, nil }, nil
		}), scope)
		testutil.FailErr(t, "bind read-only", err)
		if frame.Namespace() != "db_2" {
			t.Fatal(frame.Namespace())
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal("read allocated storage", err)
		}
		return frame
	}
	restart()
	capture()
	restart()
	if _, err := r.AttachRoot(ctx, p.ID, project.AttachRootParams{Label: "db_2", Path: t.TempDir()}); !errors.Is(err, project.ErrReservedRootLabel) {
		t.Fatal("stale alias admitted", err)
	}
	renamed := "next"
	_, err = r.PatchRoot(ctx, p.ID, p.Roots[0].ID, project.PatchRootParams{Label: &renamed})
	testutil.FailErr(t, "rename", err)
	countRows := func() int {
		var count int
		testutil.FailErr(t, "metadata count", store.QueryRowContext(ctx, "SELECT count(*) FROM store_meta WHERE key GLOB 'workspace-bindings/v1/abcdefghij*'").Scan(&count))
		return count
	}
	for round := range 2 {
		restart()
		for _, label := range []string{"db", "next"} {
			_, err := r.PatchRoot(ctx, p.ID, p.Roots[0].ID, project.PatchRootParams{Label: &label})
			testutil.FailErr(t, "rename back", err)
		}
		if countRows() != 3 {
			t.Fatalf("unbounded spelling records at round %d: %d", round, countRows())
		}
	}
	restart()
	_, err = r.DetachRoot(ctx, p.ID, p.Roots[1].ID)
	testutil.FailErr(t, "detach", err)
	restart()
	for _, label := range []string{"lib", "db"} {
		_, err := r.AttachRoot(ctx, p.ID, project.AttachRootParams{Label: label, Path: t.TempDir()})
		testutil.FailErr(t, "replacement", err)
	}
	restart()
	frame := capture()
	if len(frame.Entries()) != 3 {
		t.Fatal(frame.Entries())
	}
	for _, name := range []string{"lib.db", "db.db"} {
		if _, err := frame.Lookup(name); err == nil {
			t.Fatal("detached operand reused", name)
		}
	}
	if _, err := frame.Lookup("next.db"); err != nil {
		t.Fatal("continuity lost", err)
	}
	_, err = store.ExecContext(ctx, "UPDATE store_meta SET value='{}' WHERE key='workspace-bindings/v1/abcdefghij/000001'")
	testutil.FailErr(t, "corrupt history", err)
	restart()
	scope := workspace.Scope{Project: p.ID, Session: "abcdefghij", Actor: "reader"}
	d := workspace.NewDirectory(dir, nil)
	defer d.Close()
	if _, err := d.Capture(ctx, r.DatabaseRegistry(scope, func(context.Context, *project.Project) (project.DatabaseRootView, error) {
		return func(project.Root) (string, bool, bool, error) { return "scope", true, true, nil }, nil
	}), scope); err == nil {
		t.Fatal("corruption allowed retarget")
	}
	testutil.FailErr(t, "remove session lifecycle metadata", r.ReleaseDatabaseNamespace(t.Context(), "abcdefghij"))
	if countRows() != 0 {
		t.Fatal("retired metadata retained")
	}
}

// TestRootAuthorityNeverRepeats restarts after every rename. A name that
// returns must not bring back the approvals given for it before.
func TestRootAuthorityNeverRepeats(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "project.db")
	r := project.NewSQLRegistry(store)
	p, err := r.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "src"}, {Path: t.TempDir(), Label: "lib"}}})
	testutil.FailErr(t, "create project", err)
	scope := workspace.Scope{Project: p.ID, Session: "chat", Actor: "worker"}
	authority := func() (renamed, other string) {
		testutil.FailErr(t, "inventory", r.DatabaseRegistry(scope, func(context.Context, *project.Project) (project.DatabaseRootView, error) {
			return func(project.Root) (string, bool, bool, bool) { return "actor", true, false, false }, nil
		}).WithInventory(ctx, func(inv workspace.Inventory) error {
			for _, root := range inv.Roots {
				if root.ID == p.Roots[0].ID {
					renamed = root.Authority
				} else {
					other = root.Authority
				}
			}
			return nil
		}))
		return renamed, other
	}
	first, untouched := authority()
	seen := map[string]bool{first: true}
	for _, label := range []string{"away", "src", "away", "src"} {
		_, err := r.PatchRoot(ctx, p.ID, p.Roots[0].ID, project.PatchRootParams{Label: &label})
		testutil.FailErr(t, "rename", err)
		live, _ := authority()
		r = project.NewSQLRegistry(store)
		testutil.FailErr(t, "restore", r.RestoreDatabaseSessions(ctx))
		restarted, other := authority()
		if seen[live] || restarted != live || other != untouched {
			t.Fatalf("live=%s restarted=%s seen=%v other=%s", live, restarted, seen, other)
		}
		seen[live] = true
	}
}

// A folder that does not answer must not hold up any folder change. Each view
// and delivery here changes folders itself, which waits forever under a lock it
// shares.
func TestDatabaseInventoryLeavesOtherFolderChangesFree(t *testing.T) {
	ctx := t.Context()
	registry := project.NewSQLRegistry(testdbfixture.Open(t, "project.db"))
	create := func() *project.Project {
		p, err := registry.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "src"}}})
		testutil.FailErr(t, "create", err)
		return p
	}
	attach := func(id, label string) {
		_, err := registry.AttachRoot(ctx, id, project.AttachRootParams{Path: t.TempDir(), Label: label})
		testutil.FailErr(t, "attach "+label, err)
	}
	p, other := create(), create()
	observations := 0
	view := func(context.Context, *project.Project) (project.DatabaseRootView, error) {
		observations++
		if observations == 1 {
			attach(p.ID, "lib")
		}
		return func(root project.Root) (string, bool, bool, error) { return root.ID, true, false, nil }, nil
	}
	registryFor := func(actor string) workspace.Registry {
		return registry.DatabaseRegistry(workspace.Scope{Project: p.ID, Session: "chat", Actor: actor}, view)
	}
	peer, ok := registryFor("coordinator").(interface {
		WithPeer(context.Context, workspace.Registry, func(workspace.Inventory, workspace.Inventory) error) error
	})
	if !ok {
		t.Fatal("registry cannot project two actors")
	}
	deliveries := 0
	err := peer.WithPeer(ctx, registryFor("worker"), func(a, b workspace.Inventory) error {
		deliveries++
		attach(other.ID, "lib")
		if len(a.Roots) != 2 || len(b.Roots) != 2 || a.Generation != b.Generation {
			t.Fatalf("delivered a reading the attachment overtook: %+v %+v", a.Roots, b.Roots)
		}
		return nil
	})
	testutil.FailErr(t, "deliver", err)
	if deliveries != 1 || observations != 4 {
		t.Fatalf("deliveries=%d observations=%d, want 1 delivery after one repeated reading", deliveries, observations)
	}
}

// A restored chat keeps its database name from the first folder change on, even
// when the project could not be read while the engine started.
func TestRestoredChatKeepsItsDatabaseNameAfterAFailedRead(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "project.db")
	seed := project.NewSQLRegistry(store)
	p, err := seed.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "db"}}})
	testutil.FailErr(t, "create", err)
	testdbseed.InsertSession(t, store, "chat", p.ID)
	_, err = store.ExecContext(ctx, "UPDATE sessions SET scratch_name='abcdefghij' WHERE id='chat'")
	testutil.FailErr(t, "assign name", err)

	var created string
	testutil.FailErr(t, "read project", store.QueryRowContext(ctx, "SELECT created_at FROM projects WHERE id=?", p.ID).Scan(&created))
	setCreated := func(value string) {
		_, err := store.ExecContext(ctx, "UPDATE projects SET created_at=? WHERE id=?", value, p.ID)
		testutil.FailErr(t, "set project time", err)
	}
	setCreated("unreadable")

	r := project.NewSQLRegistry(store)
	testutil.FailErr(t, "restore", r.RestoreDatabaseSessions(ctx))
	reg := r.DatabaseRegistry(workspace.Scope{Project: p.ID, Session: "abcdefghij", Actor: "reader"}, func(context.Context, *project.Project) (project.DatabaseRootView, error) {
		return func(project.Root) (string, bool, bool, error) { return "scope", true, true, nil }, nil
	})
	namespace := func() (string, error) {
		var name string
		err := reg.WithInventory(ctx, func(inv workspace.Inventory) error { name = inv.Namespace; return nil })
		return name, err
	}
	if _, err := namespace(); err == nil {
		t.Fatal("an unreadable project was served")
	}
	setCreated(created)
	if _, err := r.AttachRoot(ctx, p.ID, project.AttachRootParams{Path: t.TempDir(), Label: "db_2"}); !errors.Is(err, project.ErrReservedRootLabel) {
		t.Fatalf("a folder took the chat's name: %v", err)
	}
	if name, err := namespace(); err != nil || name != "db_2" {
		t.Fatalf("namespace=%q err=%v, want db_2", name, err)
	}
}

func TestDatabaseInventoryChecksActorOncePerDelivery(t *testing.T) {
	ctx := t.Context()
	registry := project.NewSQLRegistry(testdbfixture.Open(t, "project.db"))
	p, err := registry.Create(ctx, project.CreateParams{Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "src"}, {Path: t.TempDir(), Label: "lib"}}})
	testutil.FailErr(t, "roots", err)
	actors, paths, deliveries := 0, 0, 0
	allowed := true
	reg := registry.DatabaseRegistry(workspace.Scope{Project: p.ID, Session: "chat", Actor: "worker"}, func(context.Context, *project.Project) (project.DatabaseRootView, error) {
		actors++
		if !allowed {
			return nil, workspace.ErrStale
		}
		return func(root project.Root) (string, bool, bool, error) { paths++; return root.ID, true, true, nil }, nil
	})
	visit := func(inv workspace.Inventory) error {
		deliveries++
		if len(inv.Roots) != len(p.Roots) {
			t.Fatal("incomplete inventory")
		}
		return nil
	}
	for i := 1; i <= 2; i++ {
		testutil.FailErr(t, "delivery", reg.WithInventory(ctx, visit))
		if actors != i || paths != i*len(p.Roots) || deliveries != i {
			t.Fatalf("actors=%d roots=%d deliveries=%d", actors, paths, deliveries)
		}
	}
	allowed = false
	if err := reg.WithInventory(ctx, visit); !errors.Is(err, workspace.ErrStale) || actors != 3 || paths != 2*len(p.Roots) || deliveries != 2 {
		t.Fatalf("revocation: %v actors=%d roots=%d deliveries=%d", err, actors, paths, deliveries)
	}
}
