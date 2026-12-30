//go:build !windows

package sourcesnapshot

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSnapshotNamesKeepEdgeSpaces(t *testing.T) {
	ctx := t.Context()
	store := openSnapshotStore(t)
	root := t.TempDir()
	coverControlledRoots(t, root)
	req := Request{Roots: []Root{{Path: root}}}
	writeSource(t, root, "a ", "only")
	first, err := store.Ensure(ctx, req)
	testutil.FailErr(t, "initial capture", err)
	check := func(snap Snapshot, name, want string) {
		t.Helper()
		has, err := store.HasPath(ctx, snap.ID, root, name)
		testutil.FailErr(t, "manifest presence", err)
		rows, err := store.EntriesUnder(ctx, snap.ID, root, "./"+name)
		testutil.FailErr(t, "manifest enumeration", err)
		entry, held, err := store.Lookup(ctx, snap.ID, root, name)
		testutil.FailErr(t, "manifest lookup", err)
		live, found, err := store.Identify(ctx, root, name)
		testutil.FailErr(t, "live identity", err)
		if want == "" {
			if has || held || found || len(rows) != 0 {
				t.Errorf("missing %q selected a neighbor: %v %v %v %+v", name, has, held, found, rows)
			}
			return
		}
		if !has || !held || !found || len(rows) != 1 || rows[0].Path != name || entry.Path != name || live.Path != name {
			t.Errorf("name %q was not preserved: %v %q %q %+v", name, has, entry.Path, live.Path, rows)
			return
		}
		data, err := store.Bytes(ctx, rows[0])
		testutil.FailErr(t, "read named bytes", err)
		if string(data) != want {
			t.Errorf("%q returned %q, want %q", name, data, want)
		}
	}
	check(first, "a ", "only")
	check(first, "a", "")
	check(first, " ", "")
	writeSource(t, root, "a", "plain")
	writeSource(t, root, "a ", "changed")
	writeSource(t, root, " ", "space")
	notifyChange(root, "a", "a ", " ")
	second, err := store.Ensure(ctx, req)
	testutil.FailErr(t, "capture siblings", err)
	check(second, "a ", "changed")
	check(second, "a", "plain")
	check(second, " ", "space")
	check(second, " a", "")
}
