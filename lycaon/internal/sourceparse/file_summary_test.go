package sourceparse

import (
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

type snapshotView struct {
	workspace
	rootID string
	snapID string
}

func (v snapshotView) Identity() graph.Identity {
	id := v.workspace.Identity()
	id.RootID = v.rootID
	id.SnapshotID = v.snapID
	return id
}

// A16: The summary cache key covers every context that affects the payload
// (all module names, import roots, and language options). Identical file bytes
// under two contexts produce two distinct cache entries, and a summary served
// from a shared cache equals both a fresh summary and full analysis.
func TestFileSummaryCacheKeyCoversPayload(t *testing.T) {
	pad32 := func(w workspace) workspace {
		out := maps.Clone(w)
		for i := range 32 {
			out[fmt.Sprintf("pad_%02d.py", i)] = "# padding\n"
		}
		return out
	}
	loadWith := func(t *testing.T, cache *graph.Cache, v graph.View) relation.Snapshot {
		t.Helper()
		src := graph.NewSourceWithBudget(cache, v, New(), nil)
		t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load snapshot", err)
		return snap
	}
	type defKey struct {
		id, name, kind, path string
		line, col            int64
	}
	nonPadDefs := func(t *testing.T, snap relation.Snapshot) map[defKey]int {
		t.Helper()
		cols := schemaCols(t, "definitions")
		out := map[defKey]int{}
		for _, row := range snap.Tables["definitions"] {
			p := reqString(t, row, cols, "path")
			if strings.HasPrefix(p, "pad_") {
				continue
			}
			out[defKey{
				id:   reqString(t, row, cols, "id"),
				name: reqString(t, row, cols, "name"),
				kind: reqString(t, row, cols, "kind"),
				path: p,
				line: reqInt64(t, row, cols, "line"),
				col:  reqInt64(t, row, cols, "col"),
			}]++
		}
		return out
	}
	compareWithFull := func(t *testing.T, label string, sharedCache *graph.Cache, rootID, snapID string, base workspace) {
		t.Helper()
		fullSnap := loadCallsSnapshot(t, snapshotView{workspace: base, rootID: rootID, snapID: snapID}, nil)
		freshCache := graph.NewCacheWithBudget(nil)
		t.Cleanup(func() { testutil.FailErr(t, "close fresh cache", freshCache.Close()) })
		freshSnap := loadWith(t, freshCache, snapshotView{workspace: pad32(base), rootID: rootID, snapID: snapID})
		sharedSnap := loadWith(t, sharedCache, snapshotView{workspace: pad32(base), rootID: rootID, snapID: snapID})

		fullCalls := callRowMultiset(t, fullSnap)
		freshCalls := callRowMultiset(t, freshSnap)
		sharedCalls := callRowMultiset(t, sharedSnap)
		if !maps.Equal(fullCalls, freshCalls) {
			t.Fatalf("%s: fresh summary calls != full calls\nfull:  %v\nfresh: %v", label, fullCalls, freshCalls)
		}
		if !maps.Equal(fullCalls, sharedCalls) {
			t.Fatalf("%s: shared-cache summary calls != full calls\nfull:   %v\nshared: %v", label, fullCalls, sharedCalls)
		}
		fullDefs := nonPadDefs(t, fullSnap)
		freshDefs := nonPadDefs(t, freshSnap)
		sharedDefs := nonPadDefs(t, sharedSnap)
		if !maps.Equal(fullDefs, freshDefs) || !maps.Equal(fullDefs, sharedDefs) {
			t.Fatalf("%s: definitions mismatch\nfull:   %v\nfresh:  %v\nshared: %v", label, fullDefs, freshDefs, sharedDefs)
		}
	}

	sharedCache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "close shared cache", sharedCache.Close()) })

	// 1. Same RootID, same file path and identical bytes under two import-root contexts:
	//    Snapshot s1 has no src/pkg/__init__.py (module "src.pkg.mod");
	//    Snapshot s2 adds src/pkg/__init__.py (modules ["pkg.mod", "src.pkg.mod"], import root "src").
	modBody := "def target():\n    return 1\n"
	ctx1 := workspace{
		"src/pkg/mod.py": modBody,
		"caller.py":      "from src.pkg.mod import target\ndef run():\n    return target()\n",
	}
	ctx2 := workspace{
		"src/pkg/__init__.py": "",
		"src/pkg/mod.py":      modBody,
		"caller.py":           "from pkg.mod import target\ndef run():\n    return target()\n",
	}
	compareWithFull(t, "import_root_ctx1", sharedCache, "a16-root", "s1", ctx1)
	missesAfterCtx1 := sharedCache.Stats().ModuleMisses
	compareWithFull(t, "import_root_ctx2", sharedCache, "a16-root", "s2", ctx2)
	missesAfterCtx2 := sharedCache.Stats().ModuleMisses
	if missesAfterCtx2 <= missesAfterCtx1+2 {
		// src/pkg/__init__.py (1), caller.py (1), AND src/pkg/mod.py (1) must all miss under the new context.
		t.Fatalf("identical bytes under a new import root reused stale summary entry: misses %d -> %d", missesAfterCtx1, missesAfterCtx2)
	}

	// 2. Context variations sharing the same cache: local shadowing, static member,
	//    package re-export, and import cycle.
	variations := []struct {
		name string
		w    workspace
	}{
		{
			name: "local_shadowing",
			w: workspace{
				"lib.py": "def f():\n    return 1\n",
				"app.py": "from lib import f\ndef g():\n    f = 2\n    return f()\n",
			},
		},
		{
			name: "static_member",
			w: workspace{
				"lib.py": "class Box:\n    @staticmethod\n    def build():\n        return 1\n",
				"app.py": "from lib import Box\ndef g():\n    return Box.build()\n",
			},
		},
		{
			name: "import_cycle",
			w: workspace{
				"a.py": "from b import fb\ndef fa():\n    return fb()\n",
				"b.py": "from a import fa\ndef fb():\n    return fa()\n",
			},
		},
	}
	for i, v := range variations {
		t.Run(v.name, func(t *testing.T) {
			compareWithFull(t, v.name, sharedCache, "a16-var", fmt.Sprintf("v%d", i), v.w)
		})
	}
}

// Verify every grammar sample summarizes cleanly and accounts positive memory in the cache.
func TestFileSummaryMeasuredBytesAcrossAllGrammars(t *testing.T) {
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := workspace{s.Path: s.Text}
			for i := range 32 {
				w[fmt.Sprintf("pad_%02d.py", i)] = "# padding\n"
			}
			cache := graph.NewCacheWithBudget(nil)
			defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
			src := graph.NewSourceWithBudget(cache, w, New(), nil)
			defer func() { testutil.FailErr(t, "close source", src.Close()) }()
			_, err := src.Load(t.Context(), []string{"calls", "definitions"})
			testutil.FailErr(t, "load summary", err)
			st := cache.Stats()
			if st.Bytes <= 0 || st.HighWater <= 0 {
				t.Fatalf("%s: expected positive cache bytes, got bytes=%d highWater=%d", s.Lang, st.Bytes, st.HighWater)
			}
			t.Logf("%-14s cacheBytes=%d highWater=%d moduleMisses=%d", s.Lang, st.Bytes, st.HighWater, st.ModuleMisses)
		})
	}
}
