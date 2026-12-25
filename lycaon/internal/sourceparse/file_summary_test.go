package sourceparse

import (
	"context"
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

type fullDefRow struct {
	id, name, qualifiedName, kind, path string
	line, col                           int64
	lang                                string
}

func nonPadDefinitionMultiset(t *testing.T, snap relation.Snapshot) map[fullDefRow]int {
	t.Helper()
	cols := schemaCols(t, "definitions")
	out := map[fullDefRow]int{}
	for _, row := range snap.Tables["definitions"] {
		p := reqString(t, row, cols, "path")
		if strings.HasPrefix(p, "pad_") {
			continue
		}
		out[fullDefRow{
			id:            reqString(t, row, cols, "id"),
			name:          reqString(t, row, cols, "name"),
			qualifiedName: reqString(t, row, cols, "qualified_name"),
			kind:          reqString(t, row, cols, "kind"),
			path:          p,
			line:          reqInt64(t, row, cols, "line"),
			col:           reqInt64(t, row, cols, "col"),
			lang:          reqString(t, row, cols, "lang"),
		}]++
	}
	return out
}

type gapKey struct {
	path, reason string
}

// nonPadResolutionGaps separates unresolved call sites (diagnostics with
// stage="resolution", relation="calls", and reason!="unknown_result_use") from
// non-unresolved resolution gaps on resolved calls (such as "unknown_result_use").
func nonPadResolutionGaps(t *testing.T, snap relation.Snapshot) (unresolved map[string]int, otherGaps map[gapKey]int) {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	unresolved = map[string]int{}
	otherGaps = map[gapKey]int{}
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "stage") != "resolution" || optString(t, row, cols, "relation") != "calls" {
			continue
		}
		p := optString(t, row, cols, "path")
		if p == "" || strings.HasPrefix(p, "pad_") {
			continue
		}
		reason := reqString(t, row, cols, "reason")
		if reason == "unknown_result_use" || reason == "partial_provider" {
			otherGaps[gapKey{path: p, reason: reason}]++
			continue
		}
		unresolved[p]++
	}
	return unresolved, otherGaps
}

func pad32Python(w workspace) workspace {
	out := maps.Clone(w)
	for i := range 32 {
		out[fmt.Sprintf("pad_%02d.py", i)] = "# padding\n"
	}
	return out
}

// A1: Full row parity (all 11 calls columns, all 8 definitions columns, SQL
// exit status, and per-path unresolved counts) between live documents and
// fileSummary across every Python route fixture, grammar sample, and paired sample.
func TestPythonSummaryFullRowParityAcrossFixturesAndSamples(t *testing.T) {
	checkParity := func(t *testing.T, label string, base workspace, wantStatus int) {
		t.Helper()
		padded := pad32Python(base)
		load := func(w workspace) relation.Snapshot {
			cache := graph.NewCacheWithBudget(nil)
			t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
			src := graph.NewSourceWithBudget(cache, w, New(), nil)
			t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
			snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
			testutil.FailErr(t, "load snapshot", err)
			return snap
		}
		docSnap := load(base)
		sumSnap := load(padded)
		if docCalls, sumCalls := callRowMultiset(t, docSnap), callRowMultiset(t, sumSnap); !maps.Equal(docCalls, sumCalls) {
			t.Fatalf("%s calls mismatch\ndoc: %v\nsum: %v", label, docCalls, sumCalls)
		}
		if docDefs, sumDefs := nonPadDefinitionMultiset(t, docSnap), nonPadDefinitionMultiset(t, sumSnap); !maps.Equal(docDefs, sumDefs) {
			t.Fatalf("%s definitions mismatch\ndoc: %v\nsum: %v", label, docDefs, sumDefs)
		}
		docUnres, docOther := nonPadResolutionGaps(t, docSnap)
		sumUnres, sumOther := nonPadResolutionGaps(t, sumSnap)
		if !maps.Equal(docUnres, sumUnres) {
			t.Fatalf("%s unresolved counts mismatch\ndoc: %v\nsum: %v", label, docUnres, sumUnres)
		}
		if !maps.Equal(docOther, sumOther) {
			t.Fatalf("%s other resolution gaps mismatch\ndoc: %v\nsum: %v", label, docOther, sumOther)
		}
		sqlCalls := "SELECT caller,callee,path,line,returned,site_id,caller_id,callee_id,col,result_use,lang FROM calls ORDER BY 1,2,3,4,6;"
		if docOut, sumOut := managed(t, base).query(t, sqlCalls, wantStatus), managed(t, padded).query(t, sqlCalls, wantStatus); docOut != sumOut {
			t.Fatalf("%s SQL calls mismatch\ndoc:\n%s\nsum:\n%s", label, docOut, sumOut)
		}
	}

	// 1. Every Python route fixture and variation.
	for _, fx := range originRouteFixtures {
		if fx.lang != "python" {
			continue
		}
		type variant struct {
			name       string
			files      workspace
			wantStatus int
		}
		vs := []variant{{"base", fx.files, 0}}
		if len(fx.aliasFiles) > 0 {
			vs = append(vs, variant{"alias", fx.aliasFiles, 0})
		}
		if len(fx.memberFiles) > 0 {
			vs = append(vs, variant{"member", fx.memberFiles, 0})
		}
		if len(fx.nonExportFiles) > 0 {
			vs = append(vs, variant{"nonexport", fx.nonExportFiles, 3})
		}
		if len(fx.competing) > 0 {
			merged := maps.Clone(fx.files)
			maps.Copy(merged, fx.competing)
			vs = append(vs, variant{"competing", merged, 3})
		}
		for _, v := range vs {
			t.Run("fixture/"+fx.route+"/"+v.name, func(t *testing.T) {
				checkParity(t, fx.route+"/"+v.name, v.files, v.wantStatus)
			})
		}
	}

	// 2. Python grammar sample and paired sample (copied into two directories).
	for _, s := range grammar.Samples {
		if s.Lang != "python" {
			continue
		}
		t.Run("sample/"+s.Path, func(t *testing.T) {
			w := workspace{s.Path: s.Text}
			docSnap := loadCallsSnapshot(t, w, nil)
			unres, other := nonPadResolutionGaps(t, docSnap)
			wantStatus := 0
			if len(unres) > 0 || len(other) > 0 {
				wantStatus = 3
			}
			checkParity(t, "sample/"+s.Path, w, wantStatus)
		})
		t.Run("paired_sample/"+s.Path, func(t *testing.T) {
			w := workspace{
				"dir_a/" + s.Path: s.Text,
				"dir_b/" + s.Path: s.Text,
			}
			docSnap := loadCallsSnapshot(t, w, nil)
			unres, other := nonPadResolutionGaps(t, docSnap)
			wantStatus := 0
			if len(unres) > 0 || len(other) > 0 {
				wantStatus = 3
			}
			checkParity(t, "paired_sample/"+s.Path, w, wantStatus)
		})
	}
}

type unknownResultUseParser struct {
	base       graph.Parser
	targetPath string
}

func (p unknownResultUseParser) Version() string { return p.base.Version() + "-unknown-use" }
func (p unknownResultUseParser) Parse(ctx context.Context, f graph.File, src []byte) (graph.Syntax, error) {
	if f.Path != p.targetPath {
		return p.base.Parse(ctx, f, src)
	}
	// Root "expression" with a single "call" child exercises d.result(i) -> (nil, "unknown")
	// while the nested function_definition binds f in module scope so the call resolves.
	return graph.Syntax{
		Nodes: []graph.Node{
			{Kind: "expression", Parent: -1, Start: 0, End: len(src), Line: 1, Column: 1},
			{Kind: "call", Parent: 0, Start: 0, End: 10, Line: 1, Column: 1},
			{Kind: "identifier", Field: "function", Parent: 1, Start: 0, End: 1, Line: 1, Column: 1},
			{Kind: "argument_list", Field: "arguments", Parent: 1, Start: 1, End: 10, Line: 1, Column: 2},
			{Kind: "function_definition", Parent: 3, Start: 2, End: 9, Line: 1, Column: 3},
			{Kind: "identifier", Field: "name", Parent: 4, Start: 6, End: 7, Line: 1, Column: 7},
		},
	}, nil
}

// Discriminating case: a resolved call whose result use is unknown emits a
// resolution gap ("unknown_result_use") without counting as an unresolved call
// site, while a sibling unresolved call counts as unresolved and not as
// unknown_result_use. Both live documents and fileSummary must agree on calls,
// definitions, unresolved counts, and other resolution gaps separately.
func TestPythonSummaryDistinguishesUnresolvedFromUnknownResultUse(t *testing.T) {
	base := workspace{
		"unknown_use.py": "f(def f())\n",
		"unresolved.py":  "def g():\n    return missing()\n",
	}
	padded := pad32Python(base)
	parser := unknownResultUseParser{base: New(), targetPath: "unknown_use.py"}

	load := func(w workspace) relation.Snapshot {
		cache := graph.NewCacheWithBudget(nil)
		t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
		src := graph.NewSourceWithBudget(cache, w, parser, nil)
		t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load snapshot", err)
		return snap
	}

	docSnap := load(base)
	sumSnap := load(padded)
	if docCalls, sumCalls := callRowMultiset(t, docSnap), callRowMultiset(t, sumSnap); !maps.Equal(docCalls, sumCalls) {
		t.Fatalf("calls mismatch\ndoc: %v\nsum: %v", docCalls, sumCalls)
	}
	if len(callRowMultiset(t, docSnap)) != 1 {
		t.Fatalf("expected 1 resolved call in unknown_use.py, got %v", callRowMultiset(t, docSnap))
	}
	if docDefs, sumDefs := nonPadDefinitionMultiset(t, docSnap), nonPadDefinitionMultiset(t, sumSnap); !maps.Equal(docDefs, sumDefs) {
		t.Fatalf("definitions mismatch\ndoc: %v\nsum: %v", docDefs, sumDefs)
	}
	docUnres, docOther := nonPadResolutionGaps(t, docSnap)
	sumUnres, sumOther := nonPadResolutionGaps(t, sumSnap)
	wantUnres := map[string]int{"unresolved.py": 1}
	wantOther := map[gapKey]int{{path: "unknown_use.py", reason: "unknown_result_use"}: 1}
	if !maps.Equal(docUnres, wantUnres) || !maps.Equal(sumUnres, wantUnres) {
		t.Fatalf("unresolved counts mismatch\nwant: %v\ndoc:  %v\nsum:  %v", wantUnres, docUnres, sumUnres)
	}
	if !maps.Equal(docOther, wantOther) || !maps.Equal(sumOther, wantOther) {
		t.Fatalf("other resolution gaps mismatch\nwant: %v\ndoc:  %v\nsum:  %v", wantOther, docOther, sumOther)
	}
}

// A16: The summary cache key covers every context that affects the payload
// (all module names, import roots, and language options). Identical file bytes
// placed under paired contexts produce identical full-row results from fresh
// summary, shared-cache summary, and full analysis.
func TestFileSummaryCacheKeyCoversPayload(t *testing.T) {
	loadWith := func(t *testing.T, cache *graph.Cache, v graph.View) relation.Snapshot {
		t.Helper()
		src := graph.NewSourceWithBudget(cache, v, New(), nil)
		t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load snapshot", err)
		return snap
	}
	compareWithFull := func(t *testing.T, label string, sharedCache *graph.Cache, rootID, snapID string, base workspace) {
		t.Helper()
		fullSnap := loadCallsSnapshot(t, snapshotView{workspace: base, rootID: rootID, snapID: snapID}, nil)
		freshCache := graph.NewCacheWithBudget(nil)
		t.Cleanup(func() { testutil.FailErr(t, "close fresh cache", freshCache.Close()) })
		padded := pad32Python(base)
		freshSnap := loadWith(t, freshCache, snapshotView{workspace: padded, rootID: rootID, snapID: snapID})
		sharedSnap := loadWith(t, sharedCache, snapshotView{workspace: padded, rootID: rootID, snapID: snapID})

		fullCalls := callRowMultiset(t, fullSnap)
		freshCalls := callRowMultiset(t, freshSnap)
		sharedCalls := callRowMultiset(t, sharedSnap)
		if !maps.Equal(fullCalls, freshCalls) || !maps.Equal(fullCalls, sharedCalls) {
			t.Fatalf("%s calls mismatch\nfull:   %v\nfresh:  %v\nshared: %v", label, fullCalls, freshCalls, sharedCalls)
		}
		fullDefs := nonPadDefinitionMultiset(t, fullSnap)
		freshDefs := nonPadDefinitionMultiset(t, freshSnap)
		sharedDefs := nonPadDefinitionMultiset(t, sharedSnap)
		if !maps.Equal(fullDefs, freshDefs) || !maps.Equal(fullDefs, sharedDefs) {
			t.Fatalf("%s definitions mismatch\nfull:   %v\nfresh:  %v\nshared: %v", label, fullDefs, freshDefs, sharedDefs)
		}
		fullUnres, fullOther := nonPadResolutionGaps(t, fullSnap)
		freshUnres, freshOther := nonPadResolutionGaps(t, freshSnap)
		sharedUnres, sharedOther := nonPadResolutionGaps(t, sharedSnap)
		if !maps.Equal(fullUnres, freshUnres) || !maps.Equal(fullUnres, sharedUnres) {
			t.Fatalf("%s unresolved counts mismatch\nfull:   %v\nfresh:  %v\nshared: %v", label, fullUnres, freshUnres, sharedUnres)
		}
		if !maps.Equal(fullOther, freshOther) || !maps.Equal(fullOther, sharedOther) {
			t.Fatalf("%s other resolution gaps mismatch\nfull:   %v\nfresh:  %v\nshared: %v", label, fullOther, freshOther, sharedOther)
		}
		wantStatus := 0
		if len(fullUnres) > 0 || len(fullOther) > 0 {
			wantStatus = 3
		}
		sqlQ := "SELECT caller,callee,path,line,col,site_id,caller_id,callee_id FROM calls ORDER BY 1,2,3,4,5,6,7,8;"
		if docSQL, sumSQL := managed(t, base).query(t, sqlQ, wantStatus), managed(t, padded).query(t, sqlQ, wantStatus); docSQL != sumSQL {
			t.Fatalf("%s SQL mismatch\ndoc:\n%s\nsum:\n%s", label, docSQL, sumSQL)
		}
	}

	sharedCache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "close shared cache", sharedCache.Close()) })

	// 1. Paired import-root contexts for identical bytes at the same path.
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
		t.Fatalf("identical bytes under a new import root reused stale summary entry: misses %d -> %d", missesAfterCtx1, missesAfterCtx2)
	}

	// 2. Paired contexts across two roots sharing the same first module name ("pkg.mod")
	//    with identical bytes, where rootB also imports via the second module name ("src.pkg.mod").
	compareWithFull(t, "same_first_name_rootA", sharedCache, "root-A", "1", workspace{
		"pkg/__init__.py": "",
		"pkg/mod.py":      modBody,
		"caller.py":       "from pkg.mod import target\ndef run():\n    return target()\n",
	})
	compareWithFull(t, "same_first_name_rootB", sharedCache, "root-B", "1", workspace{
		"src/pkg/__init__.py": "",
		"src/pkg/mod.py":      modBody,
		"caller.py":           "from src.pkg.mod import target\ndef run():\n    return target()\n",
	})

	// 3. Paired contexts for identical bytes varied by local shadowing, static member, and import cycle.
	paired := []struct {
		name          string
		first, second workspace
	}{
		{
			name: "local_shadowing_pair",
			first: workspace{
				"lib.py": "def f():\n    return 1\n",
				"app.py": "from lib import f\ndef g():\n    return f()\n",
			},
			second: workspace{
				"lib.py": "def f():\n    return 1\n",
				"app.py": "from lib import f\ndef g():\n    f = 2\n    return f()\n",
			},
		},
		{
			name: "static_member_pair",
			first: workspace{
				"lib.py": "class Box:\n    @staticmethod\n    def build():\n        return 1\n",
				"app.py": "from lib import Box\ndef g():\n    return Box.build()\n",
			},
			second: workspace{
				"lib.py": "class Box:\n    @staticmethod\n    def build():\n        return 1\n",
				"app.py": "from lib import Box\ndef g(x):\n    return x.build()\n",
			},
		},
		{
			name: "import_cycle_pair",
			first: workspace{
				"a.py": "from b import fb\ndef fa():\n    return fb()\n",
				"b.py": "def fb():\n    return 1\n",
			},
			second: workspace{
				"a.py": "from b import fb\ndef fa():\n    return fb()\n",
				"b.py": "from a import fa\ndef fb():\n    return fa()\n",
			},
		},
	}
	for i, p := range paired {
		t.Run(p.name, func(t *testing.T) {
			root := fmt.Sprintf("a16-pair-%d", i)
			compareWithFull(t, p.name+"/ctx1", sharedCache, root, "1", p.first)
			compareWithFull(t, p.name+"/ctx2", sharedCache, root, "2", p.second)
		})
	}
}
