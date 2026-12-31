package survey

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// inventoryPaths walks the whole scope and records each entry with its depth below it.
func inventoryPaths(t *testing.T, inventory sourceInventory) map[string]int {
	t.Helper()
	out := map[string]int{}
	err := inventory.walk(t.Context(), func(entry sourcecatalog.Entry) sourcecatalog.WalkStep {
		out[entry.Path] = inventory.depth(entry)
		return sourcecatalog.WalkContinue
	})
	testutil.FailErr(t, "walk inventory", err)
	return out
}

func writeInventoryTree(t *testing.T, dir string, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		abs := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte("package x\n"), 0o644))
	}
}

func TestSourceInventoryForScopeColdRootPublishesCatalog(t *testing.T) {
	dir := t.TempDir()
	writeInventoryTree(t, dir, "a.go")

	catalog := sourcecatalog.New()
	root := projectroot.RootRef{ID: "root", Path: dir}
	inventory, err := sourceInventoryForScope(context.Background(), catalog, "proj", root, dir)
	testutil.FailErr(t, "root entries", err)
	if got := inventoryPaths(t, inventory); inventory.base != "." || len(got) != 1 || got["a.go"] != 1 {
		t.Fatalf("base=%q entries=%v", inventory.base, got)
	}
}

// A cold parent serves a subdirectory from its own scoped generation, rebased
// so paths and depths read as if the whole root had been walked.
func TestSourceInventoryForScopeSubdirUsesScopedSnapshot(t *testing.T) {
	dir := t.TempDir()
	writeInventoryTree(t, dir, "pkg/a.go", "pkg/inner/b.go", "other/c.go")

	catalog := sourcecatalog.New()
	root := projectroot.RootRef{ID: "root", Path: dir}
	inventory, err := sourceInventoryForScope(context.Background(), catalog, "proj", root, filepath.Join(dir, "pkg"))
	testutil.FailErr(t, "scoped entries", err)
	if !inventory.rebased || inventory.base != "pkg" {
		t.Fatalf("scoped inventory rebased=%v base=%q", inventory.rebased, inventory.base)
	}
	want := map[string]int{"pkg/a.go": 1, "pkg/inner": 1, "pkg/inner/b.go": 2}
	if got := inventoryPaths(t, inventory); !maps.Equal(got, want) {
		t.Fatalf("scoped entries = %v, want %v", got, want)
	}
}

// A ready parent generation serves the subdirectory without a second walk.
func TestSourceInventoryForScopeSubdirReusesReadyParent(t *testing.T) {
	dir := t.TempDir()
	writeInventoryTree(t, dir, "pkg/a.go", "pkg/inner/b.go", "other/c.go")

	catalog := sourcecatalog.New()
	root := projectroot.RootRef{ID: "root", Path: dir}
	_, err := sourceInventoryForScope(context.Background(), catalog, "proj", root, dir)
	testutil.FailErr(t, "warm parent", err)
	inventory, err := sourceInventoryForScope(context.Background(), catalog, "proj", root, filepath.Join(dir, "pkg"))
	testutil.FailErr(t, "subdirectory entries", err)
	if inventory.rebased || inventory.catalogRoot != "root" {
		t.Fatalf("subdirectory did not reuse the parent generation: %+v", inventory)
	}
	want := map[string]int{"pkg/a.go": 1, "pkg/inner": 1, "pkg/inner/b.go": 2}
	if got := inventoryPaths(t, inventory); !maps.Equal(got, want) {
		t.Fatalf("subdirectory entries = %v, want %v", got, want)
	}
}

func TestSourceInventoryForScopeRefreshesAfterAgentMutationInvalidation(t *testing.T) {
	dir := t.TempDir()
	writeInventoryTree(t, dir, "a.go")
	catalog := sourcecatalog.New()
	root := projectroot.RootRef{ID: "root", Path: dir}
	first, err := sourceInventoryForScope(context.Background(), catalog, "proj", root, dir)
	testutil.FailErr(t, "warm agent source inventory", err)
	if first.live || first.stale || first.snapshot.State != sourcecatalog.StateReady || first.snapshot.Revision == 0 {
		t.Fatalf("warm inventory = {live:%t stale:%t state:%q rev:%d}, want ready published snapshot",
			first.live, first.stale, first.snapshot.State, first.snapshot.Revision)
	}

	writeInventoryTree(t, dir, "late.go")
	catalog.InvalidateRoot(dir)
	inventory, err := sourceInventoryForScope(context.Background(), catalog, "proj", root, dir)
	testutil.FailErr(t, "refresh agent source inventory", err)
	if inventory.live || inventory.stale || inventory.snapshot.State != sourcecatalog.StateReady || inventory.snapshot.Revision <= first.snapshot.Revision {
		t.Fatalf("refreshed inventory = {live:%t stale:%t state:%q rev:%d}, want ready snapshot newer than rev %d",
			inventory.live, inventory.stale, inventory.snapshot.State, inventory.snapshot.Revision, first.snapshot.Revision)
	}
	if !slices.ContainsFunc(inventory.snapshot.Entries, func(entry sourcecatalog.Entry) bool { return entry.Path == "late.go" }) {
		t.Fatalf("refreshed snapshot entries = %+v, want late.go indexed in catalog", inventory.snapshot.Entries)
	}
	got := inventoryPaths(t, inventory)
	if _, ok := got["late.go"]; !ok {
		t.Fatalf("agent inventory = %v, want late.go", slices.Sorted(maps.Keys(got)))
	}
}

type unresolvedInventoryCatalog struct {
	*sourcecatalog.Catalog
	err error
}

func (c unresolvedInventoryCatalog) ObserveWithin(_ context.Context, _ string, roots []sourcecatalog.Root, _ time.Duration) (sourcecatalog.Snapshot, bool, error) {
	return sourcecatalog.Snapshot{State: sourcecatalog.StateWarming, Roots: roots}, false, c.err
}

func TestSnapshotInventoryFallsBackToLiveOnUnresolvedColdRoot(t *testing.T) {
	dir := t.TempDir()
	writeInventoryTree(t, dir, "a.go")
	root := sourcecatalog.Root{ID: "root", Path: dir}
	scope := sourceInventory{rootPath: dir, catalogRoot: "root", catalogDir: ".", rootID: "root", base: "."}
	cat := unresolvedInventoryCatalog{
		Catalog: sourcecatalog.New(),
		err:     fmt.Errorf("catalog root root: %w: %w", sourcecatalog.ErrRefreshUnresolved, context.Canceled),
	}

	inventory, err := snapshotInventory(t.Context(), cat, "proj", root, scope)
	testutil.FailErr(t, "snapshotInventory unresolved cold root", err)
	if !inventory.live {
		t.Fatalf("inventory.live = false, want true fallback on cold ErrRefreshUnresolved")
	}
}
