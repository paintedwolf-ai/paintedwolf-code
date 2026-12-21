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

type callerScopeFixture struct {
	file string
	src  string
}

// Explicitly accounted unsupported callable languages from capabilities WHERE
// relation='calls' AND support<>'inapplicable'.
var noCallerOwner = map[string]string{
	"promql": "query language with no user-defined callable owner declarations",
}

// Independent caller-scope fixtures for every callable language with user-defined
// callable owners, joined against SELECT lang,support FROM capabilities WHERE
// relation='calls'.
var callerScopeFixtures = map[string]callerScopeFixture{
	"apex":       {"A.cls", "class A { static Integer target(){return 1;} static Integer clean(){return A.target();} static Integer broken(){return A.missing();} }\n"},
	"bash":       {"m.sh", "target() { echo ok; }\nclean() { target; }\nbroken() { missing; }\n"},
	"c":          {"m.c", "static int target(){return 1;}\nint clean(){return target();}\nint broken(){return missing();}\n"},
	"c_sharp":    {"M.cs", "class M {\n  public static int target() => 1;\n  int clean() => target();\n  int broken() => missing();\n}\n"},
	"cairo":      {"m.cairo", "fn target() -> felt252 { 1 }\nfn clean() -> felt252 { target() }\nfn broken() -> felt252 { missing() }\n"},
	"circom":     {"m.circom", "function target() { return 1; }\nfunction clean() { return target(); }\nfunction broken() { return missing(); }\n"},
	"clojure":    {"m.clj", "(ns m)\n(defn target [] 1)\n(defn clean [] (target))\n(defn broken [] (missing))\n"},
	"commonlisp": {"m.lisp", "(labels ((target () 1) (clean () (target)) (broken () (missing))) (clean))\n"},
	"cpp":        {"m.cpp", "int target(){return 1;}\nint clean(){return target();}\nint broken(){return missing();}\n"},
	"dart":       {"m.dart", "int target() => 1;\nint clean() => target();\nint broken() => missing();\n"},
	"elixir":     {"m.ex", "defmodule M do\n  def target(), do: 1\n  def clean(), do: target()\n  def broken(), do: missing()\nend\n"},
	"go":         {"m.go", "package p\nfunc target() int { return 1 }\nfunc clean() int { return target() }\nfunc broken() int { return missing() }\n"},
	"groovy":     {"M.groovy", "class M {\n  static int target() { return 1 }\n  int clean() { return target() }\n  int broken() { return missing() }\n}\n"},
	"hack":       {"m.hack", "<?hh\nfunction target(): int { return 1; }\nfunction clean(): int { return target(); }\nfunction broken(): int { return missing(); }\n"},
	"java":       {"M.java", "class M {\n  static int target() { return 1; }\n  int clean() { return target(); }\n  int broken() { return missing(); }\n}\n"},
	"javascript": {"m.js", "function target(){return 1}\nfunction clean(){return target()}\nfunction broken(){return missing()}\n"},
	"jsonnet":    {"m.jsonnet", "local target() = 1;\nlocal clean() = target();\nlocal broken() = missing();\n{ a: clean(), b: broken() }\n"},
	"julia":      {"m.jl", "target() = 1\nclean() = target()\nbroken() = missing()\n"},
	"kotlin":     {"m.kt", "fun target(): Int = 1\nfun clean(): Int = target()\nfun broken(): Int = missing()\n"},
	"lua":        {"m.lua", "local function target() return 1 end\nlocal function clean() return target() end\nlocal function broken() return missing() end\n"},
	"move":       {"m.move", "module 0x1::M {\n  public fun target(): u64 { 1 }\n  fun clean(): u64 { target() }\n  fun broken(): u64 { missing() }\n}\n"},
	"ocaml":      {"m.ml", "let target x = x\nlet clean x = target x\nlet broken x = missing x\n"},
	"perl":       {"m.pl", "sub target { return 1; }\nsub clean { return target(); }\nsub broken { return missing(); }\n"},
	"php":        {"m.php", "<?php\nfunction target(){return 1;}\nfunction clean(){return target();}\nfunction broken(){return missing();}\n"},
	"powershell": {"m.ps1", "function target { 1 }\nfunction clean { target }\nfunction broken { missing }\n"},
	"python":     {"m.py", "def target():\n    return 1\ndef clean():\n    return target()\ndef broken():\n    return missing()\n"},
	"ql":         {"m.ql", "predicate target(int x) { x = 1 }\npredicate clean() { target(1) }\npredicate broken() { missing(1) }\n"},
	"r":          {"m.r", "target <- function() 1\nclean <- function() target()\nbroken <- function() missing()\n"},
	"ruby":       {"m.rb", "def target\n  1\nend\ndef clean\n  target()\nend\ndef broken\n  missing()\nend\n"},
	"rust":       {"m.rs", "fn target() -> i32 { 1 }\nfn clean() -> i32 { target() }\nfn broken() -> i32 { missing() }\n"},
	"scala":      {"M.scala", "object M {\n  def target(): Int = 1\n  def clean(): Int = target()\n  def broken(): Int = missing()\n}\n"},
	"scheme":     {"m.scm", "(define (target) 1)\n(define (clean) (target))\n(define (broken) (missing))\n"},
	"solidity":   {"m.sol", "contract M {\n  function target() internal pure returns(uint){return 1;}\n  function clean() public pure returns(uint){return target();}\n  function broken() public pure returns(uint){return missing();}\n}\n"},
	"swift":      {"m.swift", "func target() -> Int { return 1 }\nfunc clean() -> Int { return target() }\nfunc broken() -> Int { return missing() }\n"},
	"typescript": {"m.ts", "function target(): number { return 1 }\nfunction clean(): number { return target() }\nfunction broken(): number { return missing() }\n"},
	"vue":        {"m.vue", "<template><div>ok</div></template><script setup>\nfunction target(){return 1}\nfunction clean(){return target()}\nfunction broken(){return missing()}\n</script>\n"},
}

func assertCallerScopeTwins(t *testing.T, lang, support string, fx callerScopeFixture) {
	t.Helper()
	var baseCleanRows []string
	for _, size := range []int{31, 32, 33} {
		w := padWorkspaceTo(workspace{fx.file: fx.src}, size)
		sess := openSession(t, w)
		t.Cleanup(sess.close)
		targetRes := sess.run(1<<40, "SELECT id FROM definitions WHERE name='target';")
		cleanRes := sess.run(1<<40, "SELECT id FROM definitions WHERE name='clean';")
		unresRes := sess.run(1<<40, "SELECT id FROM definitions WHERE name='broken';")
		if len(targetRes.rows) != 1 || len(cleanRes.rows) != 1 || len(unresRes.rows) != 1 {
			t.Fatalf("%s size=%d missing owner/target IDs: target=%+v clean=%+v unres=%+v", lang, size, targetRes, cleanRes, unresRes)
		}
		targetID, cleanID, unresID := targetRes.rows[0], cleanRes.rows[0], unresRes.rows[0]
		if support == "supported" && cleanRes.status != 0 {
			t.Fatalf("%s size=%d lexical definitions status=%d, want 0", lang, size, cleanRes.status)
		}

		// Unresolved caller MUST remain incomplete (status 3, 0 rows) at 31, 32, and 33.
		unresOut := sess.run(1<<40, fmt.Sprintf("SELECT caller,callee,path,line,col,site_id,caller_id,callee_id FROM calls WHERE caller_id='%s';", unresID))
		if unresOut.status != 3 || !unresOut.incomplete || len(unresOut.rows) != 0 {
			t.Fatalf("%s size=%d unresolved caller got status=%d incomplete=%t rows=%v, want status 3 with 0 rows",
				lang, size, unresOut.status, unresOut.incomplete, unresOut.rows)
		}

		// Clean sibling caller MUST resolve the exact target identity at 31, 32, and 33;
		// at 32 and 33 (summaries), per-file completeness is always incomplete (status 3).
		cleanOut := sess.run(1<<40, fmt.Sprintf("SELECT caller,callee,path,line,col,site_id,caller_id,callee_id FROM calls WHERE caller_id='%s';", cleanID))
		if len(cleanOut.rows) != 1 {
			t.Fatalf("%s size=%d clean caller rows=%v, want 1 row", lang, size, cleanOut.rows)
		}
		fields := strings.Split(cleanOut.rows[0], "|")
		if len(fields) != 8 || fields[6] != cleanID || fields[7] != targetID {
			t.Fatalf("%s size=%d clean caller row identity mismatch: got=%v want caller_id=%s callee_id=%s",
				lang, size, fields, cleanID, targetID)
		}
		if size == 31 {
			baseCleanRows = cleanOut.rows
			if support == "supported" && (cleanOut.status != 0 || cleanOut.incomplete) {
				t.Fatalf("%s size=31 lexical clean caller got status=%d incomplete=%t, want (0,false)", lang, cleanOut.status, cleanOut.incomplete)
			}
		} else {
			if cleanOut.status != 3 || !cleanOut.incomplete {
				t.Fatalf("%s size=%d summary clean caller claimed completeness: status=%d incomplete=%t", lang, size, cleanOut.status, cleanOut.incomplete)
			}
			if !slices.Equal(cleanOut.rows, baseCleanRows) {
				t.Fatalf("%s size=%d clean caller row diverged from size=31:\ngot:  %v\nwant: %v", lang, size, cleanOut.rows, baseCleanRows)
			}
		}
	}
}

func assertThresholdTwins(t *testing.T, label string, base workspace) {
	t.Helper()
	const (
		qCalls = "SELECT caller,callee,path,line,col,site_id,caller_id,callee_id,result_use,lang FROM calls WHERE path NOT LIKE 'pad_%' ORDER BY 1,2,3,4,5,6;"
		qDefs  = "SELECT id,qualified_name,kind,path,line,col FROM definitions WHERE path NOT LIKE 'pad_%' ORDER BY 1;"
		qMixed = "SELECT 'c',caller,callee,path,line,col,site_id,caller_id,callee_id FROM calls WHERE path NOT LIKE 'pad_%' ORDER BY 2,3,4,5,6,7;" +
			" SELECT 'd',id,qualified_name,kind,path,line,col FROM definitions WHERE path NOT LIKE 'pad_%' ORDER BY 2;" +
			" SELECT 'n',count(*) FROM nodes WHERE path NOT LIKE 'pad_%';"
	)
	var baseCalls, baseDefs, baseMixed statement
	for _, size := range []int{31, 32, 33} {
		w := padWorkspaceTo(base, size)
		// Verify summary projection triggers at 32+ and not at 31.
		c := managed(t, w)
		snap := loadCallsSnapshot(t, w, nil)
		unres, other := nonPadResolutionGaps(t, snap)
		wantStatus := 0
		if len(unres) > 0 || len(other) > 0 {
			wantStatus = 3
		}
		_ = c.query(t, "SELECT count(*) FROM calls;", wantStatus)
		stats := c.cache.Stats()
		if size == 31 && stats.ModuleMisses != 0 {
			t.Fatalf("%s size=31 used summaries (ModuleMisses=%d)", label, stats.ModuleMisses)
		}
		if size >= 32 && stats.ModuleMisses < 32 {
			t.Fatalf("%s size=%d did not use summaries (ModuleMisses=%d)", label, size, stats.ModuleMisses)
		}

		sess := openSession(t, w)
		gotCalls := sess.run(1<<40, qCalls)
		gotDefs := sess.run(1<<40, qDefs)
		gotMixed := sess.run(1<<40, qMixed)
		sess.close()

		if gotCalls.kind != "" || gotDefs.kind != "" || gotMixed.kind != "" {
			t.Fatalf("%s size=%d unexpected error kinds: calls=%s defs=%s mixed=%s", label, size, gotCalls.kind, gotDefs.kind, gotMixed.kind)
		}
		if gotCalls.status != wantStatus || gotCalls.incomplete != (wantStatus == 3) {
			t.Fatalf("%s size=%d calls status/incomplete mismatch: got (%d,%t) want (%d,%t)", label, size, gotCalls.status, gotCalls.incomplete, wantStatus, wantStatus == 3)
		}
		if size == 31 {
			baseCalls, baseDefs, baseMixed = gotCalls, gotDefs, gotMixed
			continue
		}
		if gotCalls.status != baseCalls.status || gotCalls.incomplete != baseCalls.incomplete || !slices.Equal(gotCalls.rows, baseCalls.rows) {
			t.Fatalf("%s size=%d calls diverged from size=31: status (%d,%t) vs (%d,%t)\ngot:  %v\nwant: %v",
				label, size, gotCalls.status, gotCalls.incomplete, baseCalls.status, baseCalls.incomplete, gotCalls.rows, baseCalls.rows)
		}
		if gotDefs.status != baseDefs.status || gotDefs.incomplete != baseDefs.incomplete || !slices.Equal(gotDefs.rows, baseDefs.rows) {
			t.Fatalf("%s size=%d definitions diverged from size=31: status (%d,%t) vs (%d,%t)\ngot:  %v\nwant: %v",
				label, size, gotDefs.status, gotDefs.incomplete, baseDefs.status, baseDefs.incomplete, gotDefs.rows, baseDefs.rows)
		}
		if gotMixed.status != baseMixed.status || gotMixed.incomplete != baseMixed.incomplete || !slices.Equal(gotMixed.rows, baseMixed.rows) {
			t.Fatalf("%s size=%d mixed query diverged from size=31: status (%d,%t) vs (%d,%t)\ngot:  %v\nwant: %v",
				label, size, gotMixed.status, gotMixed.incomplete, baseMixed.status, baseMixed.incomplete, gotMixed.rows, baseMixed.rows)
		}
	}
}

// A17: Twins across the 31/32/33-file threshold. Adding unrelated files never
// turns an unresolved caller into a proven absence; mixed queries and routes
// preserve rows, status, and completeness; a caller-scoped read over summaries
// in a file with any unresolved site is incomplete (status 3).
func TestSummaryThresholdTwinsAcrossAllLanguages(t *testing.T) {
	// 1. All 44 grammar samples at 31, 32, and 33 files: identical call rows,
	//    definition rows, mixed-relation rows, status, and completeness.
	for _, s := range grammar.Samples {
		t.Run("sample/"+s.Lang, func(t *testing.T) {
			assertThresholdTwins(t, "sample/"+s.Lang, workspace{s.Path: s.Text})
		})
	}
	// 2. All cross-file route fixtures at 31, 32, and 33 files.
	for _, fx := range originRouteFixtures {
		t.Run("route/"+fx.route, func(t *testing.T) {
			assertThresholdTwins(t, "route/"+fx.route, fx.files)
		})
	}
	// 3. Caller-scoped reads derived from authoritative registered capabilities
	//    (every registered language accounted for: inapplicable structural,
	//    noCallerOwner, or exercised at 31/32/33 with clean sibling + broken caller).
	registry := managed(t, workspace{"a.py": "def f():\n    return 1\n"})
	rawCaps := strings.TrimSpace(registry.query(t, "SELECT lang, support FROM capabilities WHERE relation='calls' ORDER BY lang;", 0))
	var seenLangs []string
	var exercised, inapplicable, accounted int
	for _, line := range strings.Split(rawCaps, "\n") {
		lang, support, ok := strings.Cut(line, "|")
		if !ok {
			t.Fatalf("unexpected capabilities row %q", line)
		}
		seenLangs = append(seenLangs, lang)
		if support == "inapplicable" {
			inapplicable++
			if _, dup := callerScopeFixtures[lang]; dup {
				t.Errorf("inapplicable language %s must not be in callerScopeFixtures", lang)
			}
			continue
		}
		_, unsupported := noCallerOwner[lang]
		fx, hasFixture := callerScopeFixtures[lang]
		if unsupported == hasFixture {
			t.Errorf("callable language %s (support=%s) needs exactly one of callerScopeFixtures or noCallerOwner", lang, support)
			continue
		}
		if unsupported {
			accounted++
			continue
		}
		exercised++
		t.Run("caller_scope/"+lang, func(t *testing.T) {
			assertCallerScopeTwins(t, lang, support, fx)
		})
	}
	if len(seenLangs) != len(grammar.Samples) || exercised == 0 || inapplicable == 0 || accounted == 0 {
		t.Fatalf("unexpected capability inventory coverage: total=%d samples=%d exercised=%d inapplicable=%d noCallerOwner=%d",
			len(seenLangs), len(grammar.Samples), exercised, inapplicable, accounted)
	}
	for lang := range callerScopeFixtures {
		if !slices.Contains(seenLangs, lang) {
			t.Errorf("stale callerScopeFixtures entry for unregistered language %s", lang)
		}
	}
	for lang := range noCallerOwner {
		if !slices.Contains(seenLangs, lang) {
			t.Errorf("stale noCallerOwner entry for unregistered language %s", lang)
		}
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

func omissionReasonsByPath(t *testing.T, snap relation.Snapshot) map[string]string {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]string{}
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "stage") != "parse" {
			continue
		}
		if p := optString(t, row, cols, "path"); p != "" {
			out[p] = reqString(t, row, cols, "reason")
		}
	}
	return out
}

func resolutionReasonsByPath(t *testing.T, snap relation.Snapshot) map[string]map[string]int {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]map[string]int{}
	for _, row := range snap.Tables["diagnostics"] {
		if optString(t, row, cols, "relation") != "calls" || reqString(t, row, cols, "stage") != "resolution" {
			continue
		}
		p := optString(t, row, cols, "path")
		if p == "" || strings.HasPrefix(p, "pad_") {
			continue
		}
		reason := reqString(t, row, cols, "reason")
		if reason == "unknown_result_use" || reason == "partial_provider" {
			continue
		}
		if out[p] == nil {
			out[p] = map[string]int{}
		}
		out[p][reason]++
	}
	return out
}

func loadCallsSnapshotWithBudget(t *testing.T, v graph.View, limit int64) (relation.Snapshot, int64, int64, int64) {
	t.Helper()
	budget := &capped{limit: limit}
	retained := &capped{limit: 1 << 40}
	cache := graph.NewCacheWithBudget(retained)
	src := graph.NewSourceWithBudget(cache, v, New(), budget)
	snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "load snapshot with budget", err)
	testutil.FailErr(t, "close source", src.Close())
	testutil.FailErr(t, "close cache", cache.Close())
	return snap, budget.peak, budget.held, retained.held
}

func loadSummaryOrDocSnapshot(t *testing.T, v graph.View, budget relation.Budget, wantSummary bool) relation.Snapshot {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
	src := graph.NewSourceWithBudget(cache, v, New(), budget)
	t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
	snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
	testutil.FailErr(t, "load snapshot", err)
	misses := cache.Stats().ModuleMisses
	if wantSummary && misses == 0 {
		t.Fatalf("expected summary projection, got ModuleMisses=0")
	}
	if !wantSummary && misses != 0 {
		t.Fatalf("expected full-document analysis, got ModuleMisses=%d", misses)
	}
	return snap
}

// A2, A3, A15 on the production 32+ file summary projection and full-document
// store: leaving out any file by size or by budget never adds a row (A2), names
// the structured omission and origin_left_out cause matching full analysis
// while competing claims preserve their designated ambiguous reason (A15), and
// partial inventory resolves no cross-file edges (A3).
func TestAllLanguageSummaryOmissionsAndPartialInventory(t *testing.T) {
	for _, fx := range originRouteFixtures {
		t.Run("omission/"+fx.route, func(t *testing.T) {
			fullDocSnap := loadSummaryOrDocSnapshot(t, fx.files, nil, false)
			fullBase := padWorkspaceTo(fx.files, len(fx.files)+32)
			fullSumSnap := loadSummaryOrDocSnapshot(t, fullBase, nil, true)
			fullCalls := callRowMultiset(t, fullSumSnap)
			if !maps.Equal(callRowMultiset(t, fullDocSnap), fullCalls) {
				t.Fatalf("baseline doc vs summary mismatch")
			}

			// 1. Vary omitted files across every file in the route by size
			//    (oversized) AND by targeted budget (resource_limit) on both stores.
			for _, target := range slices.Sorted(maps.Keys(fx.files)) {
				// 1a. Size omission (oversized) on both doc and summary stores.
				leftOutDoc := oversizedCopy(fx.files, target)
				leftOutSum := padWorkspaceTo(leftOutDoc, len(leftOutDoc)+32)

				docSnap := loadSummaryOrDocSnapshot(t, leftOutDoc, nil, false)
				sumSnap := loadSummaryOrDocSnapshot(t, leftOutSum, nil, true)
				if docOm := omissionReasonsByPath(t, docSnap); docOm[target] != "oversized" {
					t.Fatalf("doc store missing oversized omission for %s: %v", target, docOm)
				}
				if sumOm := omissionReasonsByPath(t, sumSnap); sumOm[target] != "oversized" {
					t.Fatalf("summary store missing oversized omission for %s: %v", target, sumOm)
				}
				sumCalls := callRowMultiset(t, sumSnap)
				for row, count := range sumCalls {
					if fullCalls[row] < count {
						t.Fatalf("A2 violated on summaries (oversized %s): added call row %+v", target, row)
					}
				}
				if !maps.Equal(callRowMultiset(t, docSnap), sumCalls) {
					t.Fatalf("oversized %s calls mismatch doc vs summary\ndoc: %v\nsum: %v", target, callRowMultiset(t, docSnap), sumCalls)
				}
				docSets := leftOutSetsFromSnapshot(t, docSnap)
				sumSets := leftOutSetsFromSnapshot(t, sumSnap)
				if !maps.Equal(docSets, sumSets) {
					t.Fatalf("A15 oversized %s origin_left_out sets mismatch\ndoc: %v\nsum: %v", target, docSets, sumSets)
				}
				if target == fx.declaringFile && len(sumSets) == 0 {
					t.Fatalf("A15 oversized declaring file %s emitted no origin_left_out sets", target)
				}

				// 1b. Targeted budget omission (resource_limit) on both stores.
				paddedDoc, denyBytes := padUniqueSize(fx.files, target)
				paddedSum := padWorkspaceTo(paddedDoc, len(paddedDoc)+32)
				fullPadded := callRowMultiset(t, loadSummaryOrDocSnapshot(t, paddedDoc, nil, false))

				tbDoc := &targetedBudget{targetBytes: denyBytes}
				docBudgetSnap := loadSummaryOrDocSnapshot(t, targetedBudgetView{workspace: paddedDoc, target: target, budget: tbDoc}, tbDoc, false)
				if !tbDoc.deniedTarget || omissionReasonsByPath(t, docBudgetSnap)[target] != "resource_limit" {
					t.Fatalf("doc store targeted budget did not omit %s with resource_limit: denied=%t om=%v",
						target, tbDoc.deniedTarget, omissionReasonsByPath(t, docBudgetSnap))
				}

				tbSum := &targetedBudget{targetBytes: denyBytes}
				sumBudgetSnap := loadSummaryOrDocSnapshot(t, targetedBudgetView{workspace: paddedSum, target: target, budget: tbSum}, tbSum, true)
				if !tbSum.deniedTarget || omissionReasonsByPath(t, sumBudgetSnap)[target] != "resource_limit" {
					t.Fatalf("summary store targeted budget did not omit %s with resource_limit: denied=%t om=%v",
						target, tbSum.deniedTarget, omissionReasonsByPath(t, sumBudgetSnap))
				}
				sumBudgetCalls := callRowMultiset(t, sumBudgetSnap)
				for row, count := range sumBudgetCalls {
					if fullPadded[row] < count {
						t.Fatalf("A2 violated on summaries (resource_limit %s): added call row %+v", target, row)
					}
				}
				if !maps.Equal(callRowMultiset(t, docBudgetSnap), sumBudgetCalls) {
					t.Fatalf("resource_limit %s calls mismatch doc vs summary\ndoc: %v\nsum: %v",
						target, callRowMultiset(t, docBudgetSnap), sumBudgetCalls)
				}
				docBudgetSets := leftOutSetsFromSnapshot(t, docBudgetSnap)
				sumBudgetSets := leftOutSetsFromSnapshot(t, sumBudgetSnap)
				if !maps.Equal(docBudgetSets, sumBudgetSets) {
					t.Fatalf("A15 resource_limit %s origin_left_out sets mismatch\ndoc: %v\nsum: %v",
						target, docBudgetSets, sumBudgetSets)
				}
				if target == fx.declaringFile && len(sumBudgetSets) == 0 {
					t.Fatalf("A15 resource_limit declaring file %s emitted no origin_left_out sets", target)
				}
			}

			// 2. Competing claims preserve the designated ambiguous reason on
			//    both stores (never collapsing to unbounded_dispatch or origin_left_out).
			if len(fx.competing) > 0 {
				comp := maps.Clone(fx.files)
				maps.Copy(comp, fx.competing)
				compDocSnap := loadSummaryOrDocSnapshot(t, comp, nil, false)
				compSumSnap := loadSummaryOrDocSnapshot(t, padWorkspaceTo(comp, len(comp)+32), nil, true)
				if got := leftOutSetsFromSnapshot(t, compSumSnap); len(got) != 0 {
					t.Fatalf("A15 competing control emitted unexpected origin_left_out: %v", got)
				}
				if cf := crossFileCalls(t, compSumSnap); len(cf) != 0 {
					t.Fatalf("A15 competing control invented cross-file call: %v", cf)
				}
				docReasons := resolutionReasonsByPath(t, compDocSnap)
				sumReasons := resolutionReasonsByPath(t, compSumSnap)
				if len(docReasons) != len(sumReasons) {
					t.Fatalf("A15 competing reasons path mismatch\ndoc: %v\nsum: %v", docReasons, sumReasons)
				}
				sawAmbiguous := false
				for p, want := range docReasons {
					got := sumReasons[p]
					if !maps.Equal(want, got) {
						t.Fatalf("A15 competing reasons mismatch for %s\ndoc: %v\nsum: %v", p, want, got)
					}
					for reason := range got {
						if reason == "ambiguous_module" || reason == "ambiguous_import" || reason == "ambiguous_target" || reason == "unproven_submodule" {
							sawAmbiguous = true
						}
					}
				}
				if !sawAmbiguous {
					t.Fatalf("A15 competing control lost designated ambiguous reason: %v", sumReasons)
				}
			}
		})
		t.Run("partial_inventory/"+fx.route, func(t *testing.T) {
			padded := padWorkspaceTo(fx.files, len(fx.files)+32)
			padded["zzz_overflow.py"] = "# past cap\n"
			v := cappedInventoryView{workspace: padded, cap: len(padded) - 1}
			snap := loadSummaryOrDocSnapshot(t, v, nil, true)
			if cf := crossFileCalls(t, snap); len(cf) != 0 {
				t.Fatalf("A3 violated on summaries: partial inventory resolved cross-file calls %v", cf)
			}
		})
	}
}

// A4: Summary-answered statements (32+ files, with and without a callee filter)
// return identical rows, status, and completeness whether run alone or after
// earlier statements, including empty-row results under incomplete evidence.
func TestSummaryStatementsIndependentOfEarlierStatements(t *testing.T) {
	earlier := []string{
		"SELECT count(*) FROM nodes;",
		"SELECT count(*) FROM definitions;",
		"SELECT count(*) FROM calls;",
	}
	assertIndependent := func(t *testing.T, w workspace, q string, wantStatus int) {
		t.Helper()
		aloneSess := openSession(t, w)
		alone := aloneSess.run(1<<40, q)
		aloneSess.close()

		afterSess := openSession(t, w)
		_ = afterSess.run(1<<40, earlier...)
		after := afterSess.run(1<<40, q)
		afterSess.close()

		if alone.kind != after.kind || alone.status != after.status || alone.incomplete != after.incomplete || !slices.Equal(alone.rows, after.rows) {
			t.Fatalf("query %q differed after earlier statements: alone=(status=%d incomplete=%t rows=%d kind=%s) vs after=(status=%d incomplete=%t rows=%d kind=%s)",
				q, alone.status, alone.incomplete, len(alone.rows), alone.kind, after.status, after.incomplete, len(after.rows), after.kind)
		}
		if wantStatus >= 0 && (alone.status != wantStatus || alone.incomplete != (wantStatus == 3)) {
			t.Fatalf("query %q unexpected completeness: status=%d incomplete=%t wantStatus=%d", q, alone.status, alone.incomplete, wantStatus)
		}
	}
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			w := project(s.Lang, s.Path, s.Text, 33, 1)
			probe := openSession(t, w)
			callees := probe.run(1<<40, "SELECT DISTINCT callee FROM calls ORDER BY 1 LIMIT 1;")
			probe.close()
			queries := []string{
				"SELECT caller_id,callee_id,path,line,col FROM calls ORDER BY 1,2,3,4,5;",
				"SELECT id,qualified_name,kind,path,line,col FROM definitions ORDER BY 1;",
			}
			if len(callees.rows) == 1 && callees.rows[0] != "" {
				queries = append(queries, fmt.Sprintf("SELECT caller_id,callee_id,path,line,col FROM calls WHERE callee='%s' ORDER BY 1,2,3,4,5;", strings.ReplaceAll(callees.rows[0], "'", "''")))
			}
			for _, q := range queries {
				assertIndependent(t, w, q, -1)
			}
		})
	}
	t.Run("incomplete_empty_rows", func(t *testing.T) {
		w := padWorkspaceTo(workspace{
			"broken.py": "def f():\n    return missing()\n",
		}, 33)
		assertIndependent(t, w, "SELECT caller,callee FROM calls WHERE callee='__nonexistent__';", 3)
	})
}

func checkWholeFileSubset(t *testing.T, rows, fullRows []string) map[string]int {
	t.Helper()
	fullByPath := map[string][]string{}
	for _, r := range fullRows {
		parts := strings.Split(r, "|")
		if len(parts) < 3 {
			continue
		}
		fullByPath[parts[2]] = append(fullByPath[parts[2]], r)
	}
	gotByPath := map[string][]string{}
	for _, r := range rows {
		parts := strings.Split(r, "|")
		if len(parts) < 3 {
			continue
		}
		gotByPath[parts[2]] = append(gotByPath[parts[2]], r)
	}
	counts := map[string]int{}
	for p, got := range gotByPath {
		want, ok := fullByPath[p]
		if !ok {
			t.Fatalf("invented rows for unknown path %s: %v", p, got)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("partial file %s kept: got %d rows, want %d", p, len(got), len(want))
		}
		counts[p] = len(got)
	}
	return counts
}

// A5 & A6: Measured need per language on 33-file summary inventories plus
// cold, warm, and partially warm constrained-capacity checks on projects with
// local calls and shared declaring-file cross-file routes.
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
			if full.kind != "" || full.limitedFiles != 0 || totalRows == 0 || totalPaths != files {
				t.Fatalf("unexpected unbounded tally %+v (rows=%d paths=%d)", full, totalRows, totalPaths)
			}
			t.Logf("%-14s tally=%-11s peak=%d rows=%d", s.Lang, strings.Fields(tally)[3], full.peak, totalRows)

			for _, delta := range []int64{0, 1} {
				got := probe.run(full.peak+delta, tally)
				if got.kind != "" || got.limitedFiles != 0 || got.status != full.status || got.incomplete != full.incomplete || !slices.Equal(got.rows, full.rows) {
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
			if under.status != 3 || !under.incomplete || uPaths >= files || under.limitedFiles != int64(files-uPaths) {
				t.Fatalf("peak-1 (%d) did not leave files out: status=%d incomplete=%t paths=%d/%d limitedFiles=%d", full.peak-1, under.status, under.incomplete, uPaths, files, under.limitedFiles)
			}
			if uRows != uPaths*per {
				t.Fatalf("peak-1 kept partial file: %d rows across %d paths (%d per file)", uRows, uPaths, per)
			}
			measured++
		})
	}
	if measured != len(grammar.Samples) {
		t.Fatalf("measured %d of %d grammars", measured, len(grammar.Samples))
	}
}

type constrainedCapacityCase struct {
	name      string
	files     workspace
	localTmpl func(i int) (string, string)
}

var constrainedCapacityCases = []constrainedCapacityCase{
	{
		name: "javascript_shared_decl_and_local",
		files: workspace{
			"shared.js": "export function shared() { return 1 }\n",
			"entry.js":  "import { shared } from './shared.js';\nexport function entry() { return shared() }\n",
		},
		localTmpl: func(i int) (string, string) {
			return fmt.Sprintf("local_%02d.js", i), fmt.Sprintf("function helper_%d(){return %d}\nexport function run_%d(){return helper_%d()}\n", i, i, i, i)
		},
	},
	{
		name: "go_shared_pkg_and_local",
		files: workspace{
			"pkg/shared.go": "package pkg\nfunc Shared() int { return 1 }\n",
			"pkg/entry.go":  "package pkg\nfunc Entry() int { return Shared() }\n",
		},
		localTmpl: func(i int) (string, string) {
			return fmt.Sprintf("m%02d/local.go", i), fmt.Sprintf("package m%02d\nfunc helper() int { return %d }\nfunc Run() int { return helper() }\n", i, i)
		},
	},
	{
		name: "python_shared_decl_and_local",
		files: workspace{
			"shared.py": "def shared():\n    return 1\n",
			"entry.py":  "from shared import shared\ndef entry():\n    return shared()\n",
		},
		localTmpl: func(i int) (string, string) {
			return fmt.Sprintf("local_%02d.py", i), fmt.Sprintf("def helper():\n    return %d\ndef run():\n    return helper()\n", i)
		},
	},
}

// A5 & A6: Cold, warm, and partially warm constrained-capacity checks on
// projects with local calls and shared declaring-file cross-file routes.
func TestSummaryColdWarmPartiallyWarmConstrainedCapacity(t *testing.T) {
	const routeCalls = "SELECT caller_id,callee_id,path,line,col FROM calls ORDER BY 3,4,5,1,2;"
	for _, tc := range constrainedCapacityCases {
		t.Run(tc.name, func(t *testing.T) {
			w := maps.Clone(tc.files)
			for i := 0; len(w) < 34; i++ {
				p, src := tc.localTmpl(i)
				w[p] = src
			}
			// Measure independent baselines for cold, warm, and partially warm.
			coldBase := openSession(t, w)
			coldFull := coldBase.run(1<<40, routeCalls)
			coldBase.close()
			if coldFull.kind != "" || len(coldFull.rows) == 0 {
				t.Fatalf("cold baseline failed: %+v", coldFull)
			}

			warmSess := openSession(t, w)
			defer warmSess.close()
			_ = warmSess.run(1<<40, routeCalls)
			warmFull := warmSess.run(1<<40, routeCalls)
			if warmFull.kind != "" || !slices.Equal(warmFull.rows, coldFull.rows) {
				t.Fatalf("warm baseline diverged from cold: %+v", warmFull)
			}

			// Partially warm: pre-warm half of the files in a shared cache, then
			// run the full 34-file workspace against that same cache.
			half := workspace{}
			keys := slices.Sorted(maps.Keys(w))
			for _, k := range keys[:len(keys)/2] {
				half[k] = w[k]
			}
			runPartiallyWarm := func(limit int64) (relation.Snapshot, graph.Stats, int64, int64) {
				retained := &capped{limit: 1 << 40}
				cache := graph.NewCacheWithBudget(retained)
				t.Cleanup(func() { testutil.FailErr(t, "close partial cache", cache.Close()) })
				// Warm half the inventory by padding to 32 with unrelated files that
				// won't appear in w, populating cache entries for keys[:len/2].
				warmSeed := padWorkspaceTo(half, 32)
				s0 := graph.NewSourceWithBudget(cache, snapshotView{workspace: warmSeed, rootID: "pw-root", snapID: "1"}, New(), nil)
				_, err := s0.Load(t.Context(), []string{"calls"})
				testutil.FailErr(t, "seed partial cache", err)
				testutil.FailErr(t, "close seed source", s0.Close())
				before := cache.Stats()

				budget := &capped{limit: limit}
				s1 := graph.NewSourceWithBudget(cache, snapshotView{workspace: w, rootID: "pw-root", snapID: "1"}, New(), budget)
				snap, err := s1.Load(t.Context(), []string{"calls", "definitions"})
				testutil.FailErr(t, "load partial warm", err)
				testutil.FailErr(t, "close partial source", s1.Close())
				after := cache.Stats()
				delta := graph.Stats{
					ModuleHits:   after.ModuleHits - before.ModuleHits,
					ModuleMisses: after.ModuleMisses - before.ModuleMisses,
				}
				return snap, delta, budget.peak, budget.held
			}
			pwFullSnap, pwDelta, pwPeak, pwHeld := runPartiallyWarm(1 << 40)
			if pwHeld != 0 || pwDelta.ModuleHits == 0 || pwDelta.ModuleMisses == 0 {
				t.Fatalf("expected mixed hits and misses for partially warm cache, got %+v held=%d", pwDelta, pwHeld)
			}
			if len(omissionReasonsByPath(t, pwFullSnap)) != 0 {
				t.Fatalf("unbounded partially warm run omitted files: %v", omissionReasonsByPath(t, pwFullSnap))
			}

			// Check whole-file subset, monotonicity, and structured resource_limit
			// omissions under constrained capacity for cold, warm, and partially warm.
			// Warm stepped budgets:
			prevPaths := len(w)
			for _, limit := range []int64{warmFull.peak, warmFull.peak - 1, warmFull.peak - 4096, warmFull.peak - 16384} {
				got := warmSess.run(limit, routeCalls)
				if got.kind != "" {
					t.Fatalf("warm limit %d ended %s", limit, got.kind)
				}
				kept := checkWholeFileSubset(t, got.rows, warmFull.rows)
				if len(kept) > prevPaths {
					t.Fatalf("warm monotonicity violated at limit %d: kept %d > prev %d", limit, len(kept), prevPaths)
				}
				if limit < warmFull.peak && (got.status != 3 || !got.incomplete) {
					t.Fatalf("warm limit %d below peak claimed completeness: status=%d incomplete=%t", limit, got.status, got.incomplete)
				}
				prevPaths = len(kept)
			}
			// Cold constrained capacity (step below concurrent cold peak so
			// sequential drain is also exercised under a genuine limit):
			coldSnap, coldPeak, coldHeld, _ := loadCallsSnapshotWithBudget(t, w, 1<<40)
			coldFullCalls := callRowMultiset(t, coldSnap)
			if coldHeld != 0 || len(omissionReasonsByPath(t, coldSnap)) != 0 {
				t.Fatalf("cold unbounded snapshot leaked or omitted: held=%d om=%v", coldHeld, omissionReasonsByPath(t, coldSnap))
			}
			sawColdOmission := false
			for _, limit := range []int64{coldPeak - 1, coldPeak * 3 / 4, coldPeak / 2, coldPeak / 4, coldPeak / 8} {
				if limit <= 0 {
					continue
				}
				coldUnder, cPeak, cHeld, _ := loadCallsSnapshotWithBudget(t, w, limit)
				if cPeak > limit || cHeld != 0 {
					t.Fatalf("cold limit %d exceeded or leaked: peak=%d held=%d", limit, cPeak, cHeld)
				}
				for row, count := range callRowMultiset(t, coldUnder) {
					if coldFullCalls[row] < count {
						t.Fatalf("cold limit %d invented call row %+v", limit, row)
					}
				}
				if om := omissionReasonsByPath(t, coldUnder); len(om) > 0 {
					sawColdOmission = true
					break
				}
			}
			if !sawColdOmission {
				t.Fatalf("cold constrained capacity produced no structured resource_limit omissions below peak %d", coldPeak)
			}
			// Partially warm constrained capacity:
			pwFullCalls := callRowMultiset(t, pwFullSnap)
			sawPWOmission := false
			for _, limit := range []int64{pwPeak - 1, pwPeak * 3 / 4, pwPeak / 2, pwPeak / 4, pwPeak / 8} {
				if limit <= 0 {
					continue
				}
				pwUnder, _, pPeak, pHeld := runPartiallyWarm(limit)
				if pPeak > limit || pHeld != 0 {
					t.Fatalf("partially warm limit %d exceeded or leaked: peak=%d held=%d", limit, pPeak, pHeld)
				}
				for row, count := range callRowMultiset(t, pwUnder) {
					if pwFullCalls[row] < count {
						t.Fatalf("partially warm limit %d invented call row %+v", limit, row)
					}
				}
				if om := omissionReasonsByPath(t, pwUnder); len(om) > 0 {
					sawPWOmission = true
					break
				}
			}
			if !sawPWOmission {
				t.Fatalf("partially warm constrained capacity produced no structured resource_limit omissions below peak %d", pwPeak)
			}
		})
	}
}

// Item 4: Many unresolved call sites with few definitions must be bounded
// under the invocation account and roll back atomically on ErrLimit without
// leaking partial definitions or diagnostics for omitted files.
func TestSummaryUnresolvedDiagnosticsBudgetAndAtomicRollback(t *testing.T) {
	const (
		files       = 33
		unresPerDoc = 400
	)
	var body strings.Builder
	body.WriteString("def f():\n")
	for i := range unresPerDoc {
		fmt.Fprintf(&body, "    missing_%d()\n", i)
	}
	src := body.String()
	w := workspace{}
	for i := range files {
		w[fmt.Sprintf("u_%02d.py", i)] = src
	}

	fullSnap, fullPeak, fullHeld, fullRetained := loadCallsSnapshotWithBudget(t, w, 1<<40)
	if fullHeld != 0 || fullRetained != 0 {
		t.Fatalf("unbounded unresolved run leaked budget: held=%d retained=%d", fullHeld, fullRetained)
	}
	if got := len(fullSnap.Tables["definitions"]); got != files*2 {
		t.Fatalf("unbounded definitions=%d, want %d", got, files*2)
	}
	fullResByPath := resolutionReasonsByPath(t, fullSnap)
	if len(fullResByPath) != files {
		t.Fatalf("unbounded unresolved paths=%d, want %d", len(fullResByPath), files)
	}
	for p, reasons := range fullResByPath {
		total := 0
		for _, c := range reasons {
			total += c
		}
		if total != unresPerDoc {
			t.Fatalf("file %s unresolved count=%d, want %d", p, total, unresPerDoc)
		}
	}

	// Constrain budget below fullPeak so some files fit and others roll back
	// atomically while charging unresolved diagnostic work.
	limit := fullPeak - int64(unresPerDoc*256*4)
	if limit <= 0 {
		limit = fullPeak / 2
	}
	tightSnap, tightPeak, tightHeld, tightRetained := loadCallsSnapshotWithBudget(t, w, limit)
	if tightPeak > limit || tightHeld != 0 || tightRetained != 0 {
		t.Fatalf("tight unresolved run exceeded or leaked: peak=%d limit=%d held=%d retained=%d", tightPeak, limit, tightHeld, tightRetained)
	}
	omitted := omissionReasonsByPath(t, tightSnap)
	if len(omitted) == 0 || len(omitted) == files {
		t.Fatalf("expected partial file omission under tight diagnostic budget %d (fullPeak=%d), got %d/%d omitted", limit, fullPeak, len(omitted), files)
	}
	for p, reason := range omitted {
		if reason != "resource_limit" {
			t.Fatalf("unexpected omission reason for %s: %q", p, reason)
		}
	}
	defCols := schemaCols(t, "definitions")
	defPaths := map[string]int{}
	for _, row := range tightSnap.Tables["definitions"] {
		defPaths[reqString(t, row, defCols, "path")]++
	}
	tightResByPath := resolutionReasonsByPath(t, tightSnap)
	for p := range w {
		if omitted[p] != "" {
			if defPaths[p] != 0 || len(tightResByPath[p]) != 0 {
				t.Fatalf("omitted file %s leaked partial rows after rollback: defs=%d diags=%v", p, defPaths[p], tightResByPath[p])
			}
			continue
		}
		if defPaths[p] != 2 {
			t.Fatalf("kept file %s defs=%d, want 2", p, defPaths[p])
		}
		total := 0
		for _, c := range tightResByPath[p] {
			total += c
		}
		if total != unresPerDoc {
			t.Fatalf("kept file %s unresolved diagnostics=%d, want %d", p, total, unresPerDoc)
		}
	}
}

// F26: Full-document resolution (resolve.go) and summary projection (callee.go)
// share classifyUnresolved as a single owner across ambiguity, single
// noncallable, candidate overflow, and missing origin without manufacturing
// candidate rows on summary reads.
func TestSharedUnresolvedClassificationParity(t *testing.T) {
	var overflowDecls strings.Builder
	overflowDecls.WriteString("package pkg\n")
	for range graph.MaxCandidates + 2 {
		overflowDecls.WriteString("func F() int { return 1 }\n")
	}
	overflow := workspace{
		"pkg/decls.go":  overflowDecls.String(),
		"pkg/caller.go": "package pkg\nfunc Caller() int { return F() }\n",
	}
	cases := []struct {
		name       string
		files      workspace
		callerPath string
		wantReason string
	}{
		{
			name: "ambiguous_target",
			files: workspace{
				"pkg/a.go":      "package pkg\nfunc F() int { return 1 }\n",
				"pkg/b.go":      "package pkg\nfunc F() int { return 2 }\n",
				"pkg/caller.go": "package pkg\nfunc Caller() int { return F() }\n",
			},
			callerPath: "pkg/caller.go",
			wantReason: "ambiguous_target",
		},
		{
			name: "unknown_callable",
			files: workspace{
				"box.py":    "class Box:\n    pass\n",
				"caller.py": "from box import Box\ndef g():\n    return Box()\n",
			},
			callerPath: "caller.py",
			wantReason: "unknown_callable",
		},
		{
			name:       "candidate_overflow",
			files:      overflow,
			callerPath: "pkg/caller.go",
			wantReason: "candidate_overflow",
		},
		{
			name: "origin_left_out",
			files: oversizedCopy(workspace{
				"lib.py":    "def f():\n    return 1\n",
				"caller.py": "from lib import f\ndef g():\n    return f()\n",
			}, "lib.py"),
			callerPath: "caller.py",
			wantReason: "origin_left_out",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			docSnap := loadSummaryOrDocSnapshot(t, tc.files, nil, false)
			sumSnap := loadSummaryOrDocSnapshot(t, padWorkspaceTo(tc.files, len(tc.files)+32), nil, true)
			if len(sumSnap.Tables["call_candidates"]) != 0 {
				t.Fatalf("summary read manufactured %d call_candidates rows", len(sumSnap.Tables["call_candidates"]))
			}
			docReasons := resolutionReasonsByPath(t, docSnap)
			sumReasons := resolutionReasonsByPath(t, sumSnap)
			if !maps.Equal(docReasons[tc.callerPath], sumReasons[tc.callerPath]) {
				t.Fatalf("%s reason mismatch on %s\ndoc: %v\nsum: %v", tc.name, tc.callerPath, docReasons[tc.callerPath], sumReasons[tc.callerPath])
			}
			if sumReasons[tc.callerPath][tc.wantReason] == 0 {
				t.Fatalf("%s missing expected reason %q on %s: got %v", tc.name, tc.wantReason, tc.callerPath, sumReasons[tc.callerPath])
			}
		})
	}
}
