package sandbox

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"weak"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
)

func toolProfilesCached(key weak.Pointer[extpacks.EffectiveCatalog]) bool {
	toolProfilesCacheMu.RLock()
	defer toolProfilesCacheMu.RUnlock()
	_, ok := toolProfilesCache[key]
	return ok
}

// loadThenDropToolProfiles returns only a weak key, so the catalog is unreachable afterwards.
func loadThenDropToolProfiles(t *testing.T) weak.Pointer[extpacks.EffectiveCatalog] {
	t.Helper()
	content, err := extpacks.DiscoverStockContent()
	testutil.FailErr(t, "DiscoverStockContent failed", err)
	catalog := extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: content, Desired: extpacks.EmptyDesired()})

	first, err := LoadToolProfilesWithCatalog(catalog)
	testutil.FailErr(t, "first LoadToolProfilesWithCatalog failed", err)
	if len(first) == 0 {
		t.Fatal("stock catalog loaded no tool profiles")
	}
	for name := range first[0].Tools {
		delete(first[0].Tools, name)
	}
	second, err := LoadToolProfilesWithCatalog(catalog)
	testutil.FailErr(t, "second LoadToolProfilesWithCatalog failed", err)
	if len(second[0].Tools) == 0 {
		t.Fatalf("mutating a returned profile changed the cached profile %q", second[0].ID)
	}

	key := weak.Make(catalog)
	if !toolProfilesCached(key) {
		t.Fatal("loaded catalog has no cache entry")
	}
	return key
}

func TestToolProfilesCacheReturnsClonesAndReleasesCollectedCatalogs(t *testing.T) {
	key := loadThenDropToolProfiles(t)
	for i := 0; i < 100 && toolProfilesCached(key); i++ {
		runtime.GC()
		runtime.Gosched()
	}
	if toolProfilesCached(key) {
		t.Fatal("cache entry outlived its collected catalog")
	}
}

// packCatalog resolves one installed pack with these files.
func packCatalog(t *testing.T, files map[string]string) *extpacks.EffectiveCatalog {
	t.Helper()
	packRoot := filepath.Join(t.TempDir(), "pack")
	files["extension.yaml"] = "manifest_version: 1\nid: painted-wolf/test\nname: test\nversion: 1.0.0\ncompatibility:\n  extension_api: \"^1.0.0\"\n"
	for rel, body := range files {
		p := filepath.Join(packRoot, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write file", os.WriteFile(p, []byte(body), 0o644))
	}
	man, err := extpacks.LoadManifest(packRoot)
	testutil.FailErr(t, "LoadManifest", err)
	pack, err := extpacks.InventoryPack(extpacks.Pack{ID: "painted-wolf/test", Root: extpacks.OnDisk(packRoot)}, man)
	testutil.FailErr(t, "InventoryPack", err)
	return extpacks.Resolve(t.Context(), extpacks.ResolveInput{Packs: []extpacks.PackContent{pack}, Desired: extpacks.EmptyDesired()})
}

func TestToolProfilesPreserveMergeReconcileWritesAcrossFreshAndCachedClones(t *testing.T) {
	catalog := packCatalog(t, map[string]string{
		"tools/profiles/reconcile_on.yaml":  "id: reconcile_on\nmerge_reconcile_writes: true\ntools:\n  read: true\n",
		"tools/profiles/reconcile_off.yaml": "id: reconcile_off\nmerge_reconcile_writes: false\ntools:\n  read: true\n",
	})

	byID := func(profiles []ToolProfile) map[string]ToolProfile {
		out := make(map[string]ToolProfile, len(profiles))
		for _, p := range profiles {
			out[p.ID] = p
		}
		return out
	}

	fresh, err := LoadToolProfilesWithCatalog(catalog)
	testutil.FailErr(t, "fresh LoadToolProfilesWithCatalog failed", err)
	freshByID := byID(fresh)
	if !freshByID["reconcile_on"].MergeReconcileWrites {
		t.Fatal("fresh clone dropped MergeReconcileWrites=true")
	}
	if freshByID["reconcile_off"].MergeReconcileWrites {
		t.Fatal("fresh clone set MergeReconcileWrites=true for false declaration")
	}
	if len(freshByID["reconcile_on"].WriteGlobs) != 0 || len(freshByID["reconcile_off"].WriteGlobs) != 0 {
		t.Fatalf("MergeReconcileWrites expanded write globs: on=%v off=%v", freshByID["reconcile_on"].WriteGlobs, freshByID["reconcile_off"].WriteGlobs)
	}

	// Mutate the returned slice and confirm cached clones remain isolated.
	for i := range fresh {
		fresh[i].MergeReconcileWrites = !fresh[i].MergeReconcileWrites
	}

	cached, err := LoadToolProfilesWithCatalog(catalog)
	testutil.FailErr(t, "cached LoadToolProfilesWithCatalog failed", err)
	cachedByID := byID(cached)
	if !cachedByID["reconcile_on"].MergeReconcileWrites {
		t.Fatal("cached clone lost MergeReconcileWrites=true after caller mutation")
	}
	if cachedByID["reconcile_off"].MergeReconcileWrites {
		t.Fatal("cached clone flipped MergeReconcileWrites=false after caller mutation")
	}
}
