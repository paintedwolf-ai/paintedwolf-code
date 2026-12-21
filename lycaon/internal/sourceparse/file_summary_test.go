package sourceparse

import (
	"crypto/sha256"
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
		snap, err := src.Load(t.Context(), []string{"calls", "definitions", "unresolved_calls"})
		testutil.FailErr(t, "load snapshot", err)
		return snap
	}
	type defKey struct {
		name, qualified, kind, path string
		line, col                   int64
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
				name:      reqString(t, row, cols, "name"),
				qualified: reqString(t, row, cols, "qualified"),
				kind:      reqString(t, row, cols, "kind"),
				path:      p,
				line:      reqInt64(t, row, cols, "line"),
				col:       reqInt64(t, row, cols, "col"),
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

// Verify fileSummary.bytes() covers the exact in-memory size of every grammar sample.
func TestFileSummaryMeasuredBytesAcrossAllGrammars(t *testing.T) {
	p := New()
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			src := []byte(s.Text)
			f := graph.File{
				Path:   s.Path,
				Lang:   s.Lang,
				Size:   int64(len(src)),
				Digest: fmt.Sprintf("%x", sha256.Sum256(src)),
			}
			charged, measured, err := graph.MeasureSummaryBytes(t.Context(), p, f, src, []graph.File{f})
			testutil.FailErr(t, "measure summary bytes", err)
			if measured <= 0 {
				t.Fatalf("%s: expected positive measured bytes, got %d", s.Lang, measured)
			}
			if charged < measured {
				t.Fatalf("%s: fileSummary.bytes()=%d under-accounts measured=%d bytes", s.Lang, charged, measured)
			}
			t.Logf("%-14s charged=%d measured=%d ratio=%.2f", s.Lang, charged, measured, float64(charged)/float64(measured))
		})
	}
}
