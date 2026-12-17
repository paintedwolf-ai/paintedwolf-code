package workspace_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		if err := lease.Validate(t.Context()); !errors.Is(err, workspace.ErrStale) {
			t.Fatalf("closed lease validated: %v", err)
		}
	}
	if entries, err := os.ReadDir(private); err != nil || len(entries) != 0 {
		t.Fatal("records lease wrote session storage", entries, err)
	}
	testutil.FailErr(t, "directory releases", d.Close())
}
