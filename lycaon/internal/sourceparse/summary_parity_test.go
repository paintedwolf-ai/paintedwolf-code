package sourceparse

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// padWorkspaceTo adds source files until target of the files are parsed.
func padWorkspaceTo(base workspace, target int) workspace {
	out := maps.Clone(base)
	for name := range base {
		if filekind.LanguageForPath(name) == "" {
			target++
		}
	}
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
	docReasons, sumReasons := resolutionReasonsByPath(t, docSnap), resolutionReasonsByPath(t, sumSnap)
	if !maps.EqualFunc(docReasons, sumReasons, maps.Equal) {
		t.Fatalf("%s reasons mismatch\ndoc: %v\nsum: %v", label, docReasons, sumReasons)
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

func (v extraFileView) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	files, err := v.workspace.Files(ctx, reads)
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
		if gotHits, wantHits := after.ModuleHits-before.ModuleHits, uint64(2*len(w2)-1); gotHits != wantHits {
			t.Fatalf("expected %d cache hits (pass 1 unchanged + pass 2 all files), got %d", wantHits, gotHits)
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
	for _, s := range grammar.Samples {
		t.Run("sample/"+s.Lang, func(t *testing.T) {
			assertThresholdTwins(t, "sample/"+s.Lang, workspace{s.Path: s.Text})
		})
	}
	for _, fx := range originRouteFixtures {
		t.Run("route/"+fx.route, func(t *testing.T) {
			assertThresholdTwins(t, "route/"+fx.route, fx.files)
		})
	}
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

// A4: Summary-answered statements (32+ files, with and without a callee filter)
// return identical rows, status, and completeness whether run alone or after
// earlier statements, including empty-row results under incomplete evidence.
func TestSummaryStatementsIndependentOfEarlierStatements(t *testing.T) {
	earlier := []string{
		"SELECT count(*) FROM nodes;",
		"SELECT count(*) FROM definitions;",
		"SELECT count(*) FROM calls WHERE callee='__other__';",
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

		sameInvSess := openSession(t, w)
		sameInv := sameInvSess.run(1<<40, append(slices.Clone(earlier), q)...)
		sameInvSess.close()

		if alone.kind != after.kind || alone.status != after.status || alone.incomplete != after.incomplete || !slices.Equal(alone.rows, after.rows) {
			t.Fatalf("query %q differed after earlier invocation: alone=(status=%d incomplete=%t rows=%d kind=%s) vs after=(status=%d incomplete=%t rows=%d kind=%s)",
				q, alone.status, alone.incomplete, len(alone.rows), alone.kind, after.status, after.incomplete, len(after.rows), after.kind)
		}
		if alone.kind != sameInv.kind || !slices.Equal(alone.rows, sameInv.rows) {
			t.Fatalf("query %q differed after earlier statements in same invocation: alone=(rows=%d kind=%s) vs sameInv=(rows=%d kind=%s)",
				q, len(alone.rows), alone.kind, len(sameInv.rows), sameInv.kind)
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
