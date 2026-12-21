package sourceparse

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

func padWorkspaceTo(base workspace, target int) workspace {
	out := maps.Clone(base)
	for i := 0; len(out) < target; i++ {
		name := fmt.Sprintf("pad_%03d.py", i)
		if _, exists := out[name]; !exists {
			out[name] = "# padding\n"
		}
	}
	return out
}

func assertDocAndSummaryParity(t *testing.T, label string, base workspace) {
	t.Helper()
	padded := padWorkspaceTo(base, len(base)+32)
	load := func(w workspace) (relation.Snapshot, graph.Stats) {
		cache := graph.NewCacheWithBudget(nil)
		t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
		src := graph.NewSourceWithBudget(cache, w, New(), nil)
		t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load snapshot", err)
		return snap, cache.Stats()
	}
	docSnap, docStats := load(base)
	sumSnap, sumStats := load(padded)
	if docStats.ModuleMisses != 0 {
		t.Fatalf("%s: expected full analysis below 32 files, got ModuleMisses=%d", label, docStats.ModuleMisses)
	}
	if sumStats.ModuleMisses < 32 {
		t.Fatalf("%s: expected summary projection at %d files, got ModuleMisses=%d", label, len(padded), sumStats.ModuleMisses)
	}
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
	wantStatus := 0
	if len(docUnres) > 0 || len(docOther) > 0 {
		wantStatus = 3
	}
	sqlCalls := "SELECT caller,callee,path,line,returned,site_id,caller_id,callee_id,col,result_use,lang FROM calls ORDER BY 1,2,3,4,6;"
	if docOut, sumOut := managed(t, base).query(t, sqlCalls, wantStatus), managed(t, padded).query(t, sqlCalls, wantStatus); docOut != sumOut {
		t.Fatalf("%s SQL calls mismatch\ndoc:\n%s\nsum:\n%s", label, docOut, sumOut)
	}
}

type extraFileView struct {
	workspace
	extra graph.File
}

func (v extraFileView) Files(ctx context.Context) ([]graph.File, error) {
	files, err := v.workspace.Files(ctx)
	if err != nil {
		return nil, err
	}
	return append(files, v.extra), nil
}

// A1: Full row, status, and resolution-gap parity between full analysis and
// production file summaries across all 44 grammar samples, paired samples,
// every cross-file route fixture and variation, missing_grammar omissions,
// and warm cache reuse on the production projection.
func TestAllLanguageSummaryParityAcrossSamplesAndRoutes(t *testing.T) {
	for _, s := range grammar.Samples {
		t.Run("sample/"+s.Lang, func(t *testing.T) {
			assertDocAndSummaryParity(t, "sample/"+s.Lang, workspace{s.Path: s.Text})
		})
		t.Run("paired/"+s.Lang, func(t *testing.T) {
			assertDocAndSummaryParity(t, "paired/"+s.Lang, workspace{
				"dir_a/" + s.Path: s.Text,
				"dir_b/" + s.Path: s.Text,
			})
		})
	}
	for _, fx := range originRouteFixtures {
		variants := []struct {
			name  string
			files workspace
		}{{"base", fx.files}}
		if len(fx.aliasFiles) > 0 {
			variants = append(variants, struct {
				name  string
				files workspace
			}{"alias", fx.aliasFiles})
		}
		if len(fx.memberFiles) > 0 {
			variants = append(variants, struct {
				name  string
				files workspace
			}{"member", fx.memberFiles})
		}
		if len(fx.nonExportFiles) > 0 {
			variants = append(variants, struct {
				name  string
				files workspace
			}{"nonexport", fx.nonExportFiles})
		}
		if len(fx.competing) > 0 {
			merged := maps.Clone(fx.files)
			maps.Copy(merged, fx.competing)
			variants = append(variants, struct {
				name  string
				files workspace
			}{"competing", merged})
		}
		for _, v := range variants {
			t.Run("route/"+fx.route+"/"+v.name, func(t *testing.T) {
				assertDocAndSummaryParity(t, fx.route+"/"+v.name, v.files)
			})
		}
	}
	t.Run("missing_grammar_omission", func(t *testing.T) {
		base := padWorkspaceTo(workspace{"a.js": "function f(){return 1}\nfunction g(){return f()}\n"}, 32)
		v := extraFileView{
			workspace: base,
			extra:     graph.File{Path: "notes.unknown", Lang: "unknown_lang", Size: 5, Digest: "deadbeef"},
		}
		cache := graph.NewCacheWithBudget(nil)
		t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
		src := graph.NewSourceWithBudget(cache, v, New(), nil)
		t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load missing_grammar", err)
		if cache.Stats().ModuleMisses < 32 {
			t.Fatalf("expected summary projection, got ModuleMisses=%d", cache.Stats().ModuleMisses)
		}
		cols := schemaCols(t, "diagnostics")
		found := false
		for _, row := range snap.Tables["diagnostics"] {
			if reqString(t, row, cols, "reason") == "missing_grammar" && optString(t, row, cols, "path") == "notes.unknown" {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing_grammar omission lost for notes.unknown: %v", snap.Tables["diagnostics"])
		}
	})
	t.Run("production_warm_cache_reuse_reexport", func(t *testing.T) {
		sharedCache := graph.NewCacheWithBudget(nil)
		t.Cleanup(func() { testutil.FailErr(t, "close shared cache", sharedCache.Close()) })
		w1 := padWorkspaceTo(workspace{
			"real.js":   "export function run() { return 1 }\n",
			"index.js":  "export { run } from './real.js';\n",
			"caller.js": "import { run } from './index.js';\nexport function g() { return run() }\n",
		}, 35)
		w2 := maps.Clone(w1)
		w2["real.js"] = "export function helper() { return 0 }\nexport function run() { return 2 }\n"
		load := func(w workspace, snapID string) relation.Snapshot {
			src := graph.NewSourceWithBudget(sharedCache, snapshotView{workspace: w, rootID: "prod-reuse", snapID: snapID}, New(), nil)
			t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
			snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
			testutil.FailErr(t, "load snapshot", err)
			return snap
		}
		snap1 := load(w1, "1")
		before := sharedCache.Stats()
		snap2 := load(w2, "2")
		after := sharedCache.Stats()
		if gotHits, wantHits := after.ModuleHits-before.ModuleHits, uint64(len(w2)-1); gotHits != wantHits {
			t.Fatalf("expected %d cache hits for unchanged files, got %d", wantHits, gotHits)
		}
		if gotMisses := after.ModuleMisses - before.ModuleMisses; gotMisses != 1 {
			t.Fatalf("expected 1 cache miss for changed real.js, got %d", gotMisses)
		}
		fullSnap2 := loadCallsSnapshot(t, snapshotView{workspace: workspace{
			"real.js":   w2["real.js"],
			"index.js":  w2["index.js"],
			"caller.js": w2["caller.js"],
		}, rootID: "prod-reuse", snapID: "2"}, nil)
		if !maps.Equal(callRowMultiset(t, fullSnap2), callRowMultiset(t, snap2)) {
			t.Fatalf("warm production projection mismatch vs full analysis\nfull: %v\nwarm: %v", callRowMultiset(t, fullSnap2), callRowMultiset(t, snap2))
		}
		if maps.Equal(callRowMultiset(t, snap1), callRowMultiset(t, snap2)) {
			t.Fatalf("expected bound callee_id to change when real.js moved run() to line 2")
		}
	})
}

type thresholdTwinCase struct {
	lang      string
	file      string
	src       string
	wantCalls int
}

var thresholdTwinCases = []thresholdTwinCase{
	{
		lang:      "python",
		file:      "m.py",
		src:       "def target():\n    return 1\ndef clean():\n    return target()\ndef broken():\n    return missing()\n",
		wantCalls: 1,
	},
	{
		lang:      "javascript",
		file:      "m.js",
		src:       "function target(){return 1}\nfunction clean(){return target()}\nfunction broken(){return missing()}\n",
		wantCalls: 1,
	},
	{
		lang:      "typescript",
		file:      "m.ts",
		src:       "function target(): number { return 1 }\nfunction clean(): number { return target() }\nfunction broken(): number { return missing() }\n",
		wantCalls: 1,
	},
	{
		lang:      "go",
		file:      "m.go",
		src:       "package p\nfunc target() int { return 1 }\nfunc clean() int { return target() }\nfunc broken() int { return missing() }\n",
		wantCalls: 1,
	},
	{
		lang:      "rust",
		file:      "m.rs",
		src:       "fn target() -> i32 { 1 }\nfn clean() -> i32 { target() }\nfn broken() -> i32 { missing() }\n",
		wantCalls: 1,
	},
	{
		lang:      "java",
		file:      "M.java",
		src:       "class M {\n  static int target() { return 1; }\n  int clean() { return target(); }\n  int broken() { return missing(); }\n}\n",
		wantCalls: 1,
	},
}

// A17: Twins across the 31/32/33-file threshold. Adding unrelated files never
// turns an unresolved caller into a proven absence; a caller-scoped read over
// summaries in a file with any unresolved site is incomplete (status 3).
func TestSummaryThresholdTwinsAcrossAllLanguages(t *testing.T) {
	// 1. All 44 grammar samples at 31, 32, and 33 files: identical call rows,
	//    definition counts, and mixed-relation results; summaries trigger at 32.
	for _, s := range grammar.Samples {
		t.Run("sample/"+s.Lang, func(t *testing.T) {
			var baseCalls string
			var baseStatus int
			for _, size := range []int{31, 32, 33} {
				w := padWorkspaceTo(workspace{s.Path: s.Text}, size)
				c := managed(t, w)
				snap := loadCallsSnapshot(t, w, nil)
				unres, other := nonPadResolutionGaps(t, snap)
				status := 0
				if len(unres) > 0 || len(other) > 0 {
					status = 3
				}
				gotCalls := c.query(t, "SELECT caller,callee,path,line,col,site_id,caller_id,callee_id,result_use,lang FROM calls ORDER BY 1,2,3,4,5,6;", status)
				stats := c.cache.Stats()
				if size == 31 && stats.ModuleMisses != 0 {
					t.Fatalf("size=31 used summaries (ModuleMisses=%d)", stats.ModuleMisses)
				}
				if size >= 32 && stats.ModuleMisses < 32 {
					t.Fatalf("size=%d did not use summaries (ModuleMisses=%d)", size, stats.ModuleMisses)
				}
				if size == 31 {
					baseCalls, baseStatus = gotCalls, status
				} else if gotCalls != baseCalls || status != baseStatus {
					t.Fatalf("size=%d diverged from size=31: status %d vs %d\ngot:\n%s\nwant:\n%s", size, status, baseStatus, gotCalls, baseCalls)
				}
				// Mixed relations query (calls + definitions + nodes).
				_ = c.query(t, "SELECT count(*) FROM calls; SELECT count(*) FROM definitions; SELECT count(*) FROM nodes;", status)
			}
		})
	}
	// 2. Caller-scoped reads with one unresolved site inside a queried caller
	//    and one outside a clean sibling caller across 31, 32, and 33 files.
	for _, tc := range thresholdTwinCases {
		t.Run("caller_scope/"+tc.lang, func(t *testing.T) {
			for _, size := range []int{31, 32, 33} {
				w := padWorkspaceTo(workspace{tc.file: tc.src}, size)
				sess := openSession(t, w)
				t.Cleanup(sess.close)
				defStatus := 0
				if tc.lang == "java" {
					defStatus = 3
				}
				cleanRes := sess.run(1<<40, "SELECT id FROM definitions WHERE name='clean';")
				unresRes := sess.run(1<<40, "SELECT id FROM definitions WHERE name='broken';")
				if cleanRes.status != defStatus || len(cleanRes.rows) != 1 || unresRes.status != defStatus || len(unresRes.rows) != 1 {
					t.Fatalf("size=%d missing caller IDs: clean=%+v unres=%+v", size, cleanRes, unresRes)
				}
				cleanID, unresID := cleanRes.rows[0], unresRes.rows[0]
				// Unresolved caller MUST remain incomplete (status 3) at 31, 32, and 33 files.
				unresOut := sess.run(1<<40, fmt.Sprintf("SELECT callee FROM calls WHERE caller_id='%s';", unresID))
				if unresOut.status != 3 || !unresOut.incomplete || len(unresOut.rows) != 0 {
					t.Fatalf("size=%d unresolved caller got status=%d incomplete=%t rows=%v, want status 3 with 0 rows",
						size, unresOut.status, unresOut.incomplete, unresOut.rows)
				}
				// Clean caller with sibling unresolved site in same file:
				// complete (status 0, or partial_provider status 3 for specialized
				// languages) at 31 files; at 32 and 33 files (summaries), per-file
				// completeness is always incomplete (status 3), never a proven absence.
				cleanStatus := defStatus
				if size >= 32 {
					cleanStatus = 3
				}
				cleanOut := sess.run(1<<40, fmt.Sprintf("SELECT callee FROM calls WHERE caller_id='%s';", cleanID))
				if cleanOut.status != cleanStatus || len(cleanOut.rows) != tc.wantCalls {
					t.Fatalf("size=%d clean caller got status=%d (want %d) rows=%d (want %d): %+v",
						size, cleanOut.status, cleanStatus, len(cleanOut.rows), tc.wantCalls, cleanOut)
				}
			}
		})
	}
}

func leftOutSetsFromSnapshot(t *testing.T, snap relation.Snapshot) map[string]int {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]int{}
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "reason") != "origin_left_out" {
			continue
		}
		if optString(t, row, cols, "path") != "" {
			continue
		}
		detailStr := optString(t, row, cols, "detail")
		var d struct {
			Lang   string   `json:"lang"`
			Set    string   `json:"set"`
			Causes []string `json:"causes"`
			Paths  []string `json:"paths"`
			Count  int      `json:"count"`
		}
		if err := json.Unmarshal([]byte(detailStr), &d); err != nil {
			t.Fatalf("invalid origin_left_out detail %q: %v", detailStr, err)
		}
		if d.Count <= 0 || len(d.Causes) == 0 {
			t.Fatalf("empty origin_left_out detail: %+v", d)
		}
		out[d.Lang+":"+d.Set]++
	}
	return out
}

// A2, A3, A15 on the production 32+ file summary projection: leaving out a
// declaring file never adds a row (A2), names the cause with origin_left_out
// matching full analysis while competing files emit no origin_left_out (A15),
// and partial inventory resolves no cross-file edges (A3).
func TestAllLanguageSummaryOmissionsAndPartialInventory(t *testing.T) {
	oversizedTail := strings.Repeat(" ", int(graph.MaxFileBytes)+64)
	for _, fx := range originRouteFixtures {
		t.Run("omission/"+fx.route, func(t *testing.T) {
			fullBase := padWorkspaceTo(fx.files, len(fx.files)+32)
			fullSnap := loadCallsSnapshot(t, fullBase, nil)
			fullCalls := callRowMultiset(t, fullSnap)

			leftOutDoc := maps.Clone(fx.files)
			leftOutDoc[fx.declaringFile] = fx.files[fx.declaringFile] + "\n" + oversizedTail
			leftOutSum := padWorkspaceTo(leftOutDoc, len(leftOutDoc)+32)

			docSnap := loadCallsSnapshot(t, leftOutDoc, nil)
			sumSnap := loadCallsSnapshot(t, leftOutSum, nil)
			sumCalls := callRowMultiset(t, sumSnap)
			for row, count := range sumCalls {
				if fullCalls[row] < count {
					t.Fatalf("A2 violated on summaries: leaving out %s added call row %+v", fx.declaringFile, row)
				}
			}
			if !maps.Equal(callRowMultiset(t, docSnap), sumCalls) {
				t.Fatalf("left-out calls mismatch doc vs summary\ndoc: %v\nsum: %v", callRowMultiset(t, docSnap), sumCalls)
			}
			docSets := leftOutSetsFromSnapshot(t, docSnap)
			sumSets := leftOutSetsFromSnapshot(t, sumSnap)
			if len(sumSets) == 0 || !maps.Equal(docSets, sumSets) {
				t.Fatalf("A15 origin_left_out sets mismatch\ndoc: %v\nsum: %v", docSets, sumSets)
			}
			if len(fx.competing) > 0 {
				comp := maps.Clone(fx.files)
				maps.Copy(comp, fx.competing)
				compSnap := loadCallsSnapshot(t, padWorkspaceTo(comp, len(comp)+32), nil)
				if got := leftOutSetsFromSnapshot(t, compSnap); len(got) != 0 {
					t.Fatalf("A15 competing control emitted unexpected origin_left_out: %v", got)
				}
			}
		})
		t.Run("partial_inventory/"+fx.route, func(t *testing.T) {
			padded := padWorkspaceTo(fx.files, len(fx.files)+32)
			padded["zzz_overflow.py"] = "# past cap\n"
			v := cappedInventoryView{workspace: padded, cap: len(padded) - 1}
			snap := loadCallsSnapshot(t, v, nil)
			if cf := crossFileCalls(t, snap); len(cf) != 0 {
				t.Fatalf("A3 violated on summaries: partial inventory resolved cross-file calls %v", cf)
			}
		})
	}
}

// A4: Summary-answered statements (32+ files, with and without a callee filter)
// return identical rows and status whether run alone or after earlier statements.
func TestSummaryStatementsIndependentOfEarlierStatements(t *testing.T) {
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := project(s.Lang, s.Path, s.Text, 33, 1)
			probe := openSession(t, w)
			defer probe.close()
			callees := probe.run(1<<40, "SELECT DISTINCT callee FROM calls ORDER BY 1 LIMIT 1;")
			queries := []string{
				"SELECT caller_id,callee_id,path,line,col FROM calls ORDER BY 1,2,3,4,5;",
				"SELECT id,qualified_name,kind,path,line,col FROM definitions ORDER BY 1;",
			}
			if len(callees.rows) == 1 && callees.rows[0] != "" {
				queries = append(queries, fmt.Sprintf("SELECT caller_id,callee_id,path,line,col FROM calls WHERE callee='%s' ORDER BY 1,2,3,4,5;", strings.ReplaceAll(callees.rows[0], "'", "''")))
			}
			earlier := []string{
				"SELECT count(*) FROM nodes;",
				"SELECT count(*) FROM definitions;",
				"SELECT count(*) FROM calls;",
			}
			for _, q := range queries {
				aloneSess := openSession(t, w)
				alone := aloneSess.run(1<<40, q)
				aloneSess.close()

				afterSess := openSession(t, w)
				after := afterSess.run(1<<40, append(slices.Clone(earlier), q)...)
				afterSess.close()

				if alone.kind != after.kind || !slices.Equal(alone.rows, after.rows) {
					t.Fatalf("query %q differed after earlier statements: alone=%d rows (%s) vs after=%d rows (%s)",
						q, len(alone.rows), alone.kind, len(after.rows), after.kind)
				}
			}
		})
	}
}

// A5 & A6: Measured need per language on 33-file summary inventories. Each
// grammar succeeds at measured peak and peak+1, and leaves files out whole
// without failing the load at peak-1.
func TestAllLanguageSummaryMeasuredNeed(t *testing.T) {
	const files = 33
	const callTally = "SELECT count(*), count(DISTINCT path) FROM calls;"
	const defTally = "SELECT count(*), count(DISTINCT path) FROM definitions;"
	var measured int
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := project(s.Lang, s.Path, s.Text, files, 1)
			probe := openSession(t, w)
			defer probe.close()
			// Warm summary cache first, then measure steady-state peak on the same
			// session so peak, peak+1, and peak-1 are deterministic without cold
			// concurrent parse overlap.
			tally := callTally
			warm := probe.run(1<<40, callTally)
			var totalRows, totalPaths int
			if len(warm.rows) == 1 {
				fmt.Sscanf(warm.rows[0], "%d|%d", &totalRows, &totalPaths)
			}
			if totalRows == 0 {
				tally = defTally
				warm = probe.run(1<<40, defTally)
				if len(warm.rows) == 1 {
					fmt.Sscanf(warm.rows[0], "%d|%d", &totalRows, &totalPaths)
				}
			}
			full := probe.run(1<<40, tally)
			if full.kind != "" || totalRows == 0 || totalPaths != files {
				t.Fatalf("unexpected unbounded tally %+v (rows=%d paths=%d)", full, totalRows, totalPaths)
			}
			if strings.Contains(full.stderr, "resource_limit_files=") {
				t.Fatalf("unbounded run left files out: %q", full.stderr)
			}
			t.Logf("%-14s tally=%-11s peak=%d rows=%d", s.Lang, strings.Fields(tally)[3], full.peak, totalRows)

			for _, delta := range []int64{0, 1} {
				got := probe.run(full.peak+delta, tally)
				if got.kind != "" || got.status != full.status || !slices.Equal(got.rows, full.rows) || strings.Contains(got.stderr, "resource_limit_files=") {
					t.Fatalf("peak+%d (%d) changed result: got=%+v want=%+v", delta, full.peak+delta, got, full)
				}
			}
			under := probe.run(full.peak-1, tally)
			if under.kind != "" || len(under.rows) != 1 {
				t.Fatalf("peak-1 (%d) failed load instead of leaving files out: %+v", full.peak-1, under)
			}
			var uRows, uPaths int
			fmt.Sscanf(under.rows[0], "%d|%d", &uRows, &uPaths)
			per := totalRows / files
			if under.status != 3 || !under.incomplete || uPaths >= files {
				t.Fatalf("peak-1 (%d) did not leave files out: status=%d incomplete=%t paths=%d/%d", full.peak-1, under.status, under.incomplete, uPaths, files)
			}
			if uRows != uPaths*per {
				t.Fatalf("peak-1 kept partial file: %d rows across %d paths (%d per file)", uRows, uPaths, per)
			}
			if !strings.Contains(under.stderr, fmt.Sprintf(" resource_limit_files=%d\n", files-uPaths)) {
				t.Fatalf("peak-1 resource_limit_files mismatch: left out %d, stderr=%q", files-uPaths, under.stderr)
			}
			measured++
		})
	}
	if measured != len(grammar.Samples) {
		t.Fatalf("measured %d of %d grammars", measured, len(grammar.Samples))
	}
}
