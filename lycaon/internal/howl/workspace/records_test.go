package workspace_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The records name is reserved before any label, current or retired, so no
// root ever owns it and its key survives every capture of the session. The
// first capture already holds both kinds of label.
func TestRecordsNameReservedBeforeRootLabels(t *testing.T) {
	label := strings.TrimSuffix(workspace.RecordsName, ".db")
	path := filepath.Join(t.TempDir(), "map.db")
	r := roots(root("upper", strings.ToUpper(label)), root("lower", label))
	r.Generation = 1
	r.Changes = []workspace.NameChange{{ID: "retired", Label: label, Detached: true, Generation: r.Generation}}
	f := capture(t, path, r)
	records, err := f.Lookup(workspace.RecordsName)
	testutil.FailErr(t, "lookup records", err)
	key := records.Key
	for _, spelling := range []string{workspace.RecordsName, strings.ToUpper(workspace.RecordsName)} {
		e, err := f.Lookup(spelling)
		if err != nil || !e.Records() || e.Key != key || e.RootID() != "" {
			t.Fatalf("lookup %s: %+v %v", spelling, e, err)
		}
	}
	for _, e := range f.Entries() {
		if e.Records() || strings.EqualFold(e.Name, workspace.RecordsName) {
			t.Fatalf("root entry %+v holds the reserved name", e)
		}
		if found, err := f.Lookup(e.Name); err != nil || found != e {
			t.Fatalf("root %s no longer resolves: %+v %v", e.Name, found, err)
		}
	}
	r.Generation++
	r.Changes, r.Roots = nil, nil
	empty := capture(t, path, r)
	listed, err := empty.Visible(t.Context())
	testutil.FailErr(t, "list without roots", err)
	if len(listed) != 1 || !listed[0].Records() || listed[0].Name != workspace.RecordsName || listed[0].Key != key {
		t.Fatalf("listing without roots %v", listed)
	}
	testutil.FailErr(t, "guard without roots", empty.Guard(t.Context(), []string{key}, func() error { return nil }))
	r.Scope.Actor = "worker"
	if other, err := capture(t, path, r).Lookup(workspace.RecordsName); err != nil || other.Key == key {
		t.Fatalf("records key shared across actors: %+v %v", other, err)
	}
}

// A records lease is memory only and read-only. Opening it allocates no
// session storage and acquires no source.
func TestRecordsLeaseNeverTouchesStorage(t *testing.T) {
	r := roots(root("a", "primary"))
	dir, private := t.TempDir(), t.TempDir()
	d := workspace.NewDirectory(private, nil)
	defer d.Close()
	f, err := d.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := f.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		t.Fatal("records lease acquired a source")
		return nil, nil, nil
	})
	testutil.FailErr(t, "broker", err)
	for _, readonly := range []bool{false, true} {
		lease, err := b.Open(t.Context(), filepath.Join(dir, workspace.RecordsName), readonly)
		testutil.FailErr(t, "open records", err)
		if !lease.Records || !lease.ReadOnly || !lease.Memory || !lease.New || lease.Source != nil || lease.Path != "" {
			t.Fatalf("records lease %+v", lease)
		}
		testutil.FailErr(t, "validate", lease.Validate(t.Context()))
		testutil.FailErr(t, "close", lease.Close())
	}
	if entries, err := os.ReadDir(private); err != nil || len(entries) != 0 {
		t.Fatal("records lease wrote session storage", entries, err)
	}
	testutil.FailErr(t, "directory releases", d.Close())
}

// Closing a lease takes nothing away from its caller, who may open the same
// database again. Only a caller whose access changed is told so.
func TestClosedLeaseIsNotLostAccess(t *testing.T) {
	r := roots(root("a", "primary"))
	dir := t.TempDir()
	d := workspace.NewDirectory(t.TempDir(), nil)
	defer d.Close()
	f, err := d.Capture(t.Context(), r, r.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := f.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		return fakeSource{}, closer(func() error { return nil }), nil
	})
	testutil.FailErr(t, "broker", err)
	for _, name := range []string{workspace.RecordsName, "primary.db"} {
		for range 2 {
			lease, err := b.Open(t.Context(), filepath.Join(dir, name), true)
			testutil.FailErr(t, "open "+name, err)
			testutil.FailErr(t, "validate "+name, lease.Validate(t.Context()))
			testutil.FailErr(t, "close "+name, lease.Close())
			if err := lease.Validate(t.Context()); !errors.Is(err, workspace.ErrUnreadable) || errors.Is(err, workspace.ErrStale) {
				t.Errorf("closed lease of %s answered %v", name, err)
			}
		}
	}
}

func TestRootNamesKeepTheirHoldersAcrossRenamesAndDetachments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "map.db")
	// Give p1 an existing reservation before another root asks for that name.
	const prior = "root-preview-1~0123456789abcdef-1"
	r := roots(root("p1", prior))
	before := capture(t, path, r).Entries()[0]
	r.Roots = []workspace.Root{
		root("old", prior),
		root("p1", "preview-1"),
		root("p2", "PREVIEW-1"),
		root("p3", "preview-1.db"),
		root("p4", "Preview-Alpha.DB"),
		root("rd1", "records.db"),
		root("rd2", "RECORDS.DB"),
		root("retired", "preview-2"),
		root("other", "records-1"),
	}
	r.Generation = 1
	r.Changes = []workspace.NameChange{
		{ID: "retired-prev", Label: "preview-2", Detached: true, Generation: 1},
		{ID: "retired-rec", Label: "records.db", Detached: true, Generation: 1},
	}
	f := capture(t, path, r)

	current, err := f.Lookup("PREVIEW-1.DB")
	if err != nil || current.RootID() != "p1" || current.Key != before.Key {
		t.Fatalf("renamed database: %+v %v, previously %+v", current, err, before)
	}
	for _, absent := range []string{before.Name, "preview-2.db"} {
		if got, err := f.Lookup(absent); !errors.Is(err, shell.ErrUnknownName) {
			t.Fatalf("reassigned %s: %+v %v", absent, got, err)
		}
	}

	byID := map[string]workspace.Entry{}
	for _, e := range f.Entries() {
		if strings.EqualFold(e.Name, workspace.RecordsName) {
			t.Fatalf("root %s (%q) claimed reserved operand %q", e.RootID(), e.Label, e.Name)
		}
		if found, err := f.Lookup(e.Name); err != nil || found != e {
			t.Fatalf("root %s (%s) did not resolve: %+v %v", e.RootID(), e.Name, found, err)
		}
		byID[e.RootID()] = e
	}
	for id, want := range map[string]string{
		"p1":    "preview-1.db",
		"p3":    "preview-1.db.db",
		"p4":    "Preview-Alpha.DB.db",
		"other": "records-1.db",
	} {
		if byID[id].Name != want {
			t.Fatalf("root %s got %q, want %q", id, byID[id].Name, want)
		}
	}
	for _, id := range []string{"p2", "old", "retired"} {
		if !strings.HasPrefix(byID[id].Name, byID[id].Label+"~") {
			t.Fatalf("colliding root %s got %q", id, byID[id].Name)
		}
	}
	for _, id := range []string{"rd1", "rd2"} {
		if !strings.Contains(byID[id].Name, "~") || strings.Contains(strings.ToLower(byID[id].Name), ".db~") {
			t.Fatalf("records.db-labeled root %s got %q, want records~<key>-<n>.db", id, byID[id].Name)
		}
	}

	// Rename p1, detach p2 and give their shared label to a third root.
	oldP1Name := byID["p1"].Name
	oldP2Name := byID["p2"].Name
	r.Generation = 2
	r.Changes = []workspace.NameChange{
		{ID: "p1", Label: "preview-1", Generation: 2},
		{ID: "p2", Label: "PREVIEW-1", Detached: true, Generation: 2},
	}
	r.Roots = []workspace.Root{
		root("p1", "alpha"),
		root("p5", "preview-1"),
	}
	f2 := capture(t, path, r)
	for _, stale := range []string{oldP1Name, oldP2Name} {
		if got, err := f2.Lookup(stale); !errors.Is(err, shell.ErrUnknownName) {
			t.Fatalf("retired name %s resolved to %+v after rename/detach", stale, got)
		}
	}
	alpha, err := f2.Lookup("alpha.db")
	if err != nil || alpha.Key != current.Key {
		t.Fatalf("renamed root alpha.db: %+v %v", alpha, err)
	}
	var p5 workspace.Entry
	for _, e := range f2.Entries() {
		if e.RootID() == "p5" {
			p5 = e
		}
	}
	if !strings.HasPrefix(p5.Name, "preview-1~") || p5.Key == current.Key {
		t.Fatalf("reused preview-1 root got invalid/stolen name %q", p5.Name)
	}

	// Detach p1 (alpha) and add p6 labeled alpha: alpha.db stays retired.
	r.Generation = 3
	r.Changes = []workspace.NameChange{{ID: "p1", Label: "alpha", Detached: true, Generation: 3}}
	r.Roots = []workspace.Root{root("p6", "alpha")}
	f3 := capture(t, path, r)
	if got, err := f3.Lookup("alpha.db"); !errors.Is(err, shell.ErrUnknownName) {
		t.Fatalf("retired alpha.db resolved to %+v", got)
	}
	if len(f3.Entries()) != 1 || f3.Entries()[0].Name == "alpha.db" || !strings.Contains(f3.Entries()[0].Name, "~") {
		t.Fatalf("reused alpha root got %+v, want suffixed name", f3.Entries())
	}
}
