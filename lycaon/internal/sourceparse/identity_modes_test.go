package sourceparse

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// identityFixture names a caller and, where one is proven, the file whose
// declaration each of its calls reaches.
type identityFixture struct {
	files   workspace
	caller  string
	callees []string
}

func identityFixtures() map[string]identityFixture {
	perl := workspace{"m.pl": "use P;\nsub g { return P::f(); }\n"}
	for i := range graph.MaxCandidates + 6 {
		perl[fmt.Sprintf("lib/p%02d.pm", i)] = fmt.Sprintf("package P;\nsub u%d { return 1; }\n1;\n", i)
	}
	perl["lib/p00.pm"] = "package P;\nsub f { return 1; }\n1;\n"
	const goCaller = "package p\nfunc g() int { return f() }\n"
	rust := workspace{
		"src/lib.rs":        "pub mod helper;\npub mod user;\n",
		"src/helper.rs":     "pub fn f() -> i32 { 1 }\n",
		"src/user.rs":       "use crate::helper::f;\npub fn g() -> i32 { f() }\n",
		"src/bin/helper.rs": "pub fn f() -> i32 { 2 }\n",
		"src/bin/tool.rs":   "mod helper;\nuse crate::helper::f;\nfn g() -> i32 { f() }\n",
	}
	cairo := workspace{
		"src/lib.cairo":    "mod a;\nmod m;\nmod n;\n",
		"src/a.cairo":      "pub fn b() -> felt252 { 1 }\n",
		"src/a/b.cairo":    "pub fn f() -> felt252 { 2 }\n",
		"src/member.cairo": "use crate::a::b;\nfn g() -> felt252 { b() }\n",
		"src/module.cairo": "use crate::a::b;\nfn g() -> felt252 { b::f() }\n",
	}
	// Rust modules and functions of one name are different items.
	both := workspace{
		"src/lib.rs":    "pub mod a;\npub mod member;\npub mod module;\n",
		"src/a.rs":      "pub mod b;\npub fn b() -> i32 { 1 }\n",
		"src/a/b.rs":    "pub fn f() -> i32 { 2 }\n",
		"src/member.rs": "use crate::a::b;\nfn g() -> i32 { b() }\n",
		"src/module.rs": "use crate::a::b;\nfn g() -> i32 { b::f() }\n",
	}
	python := workspace{
		"top/pkg/__init__.py": "",
		"top/pkg/lib.py":      "def f():\n    return 1\n",
		"top/pkg/app.py":      "from pkg.lib import f\ndef g():\n    return f()\n",
	}
	out := map[string]identityFixture{
		"rust binary":    {rust, "src/bin/tool.rs", []string{"src/bin/helper.rs"}},
		"rust library":   {rust, "src/user.rs", []string{"src/helper.rs"}},
		"cairo member":   {cairo, "src/member.cairo", []string{"src/a.cairo"}},
		"cairo module":   {cairo, "src/module.cairo", []string{"src/a/b.cairo"}},
		"rust member":    {both, "src/member.rs", []string{"src/a.rs"}},
		"rust module":    {both, "src/module.rs", []string{"src/a/b.rs"}},
		"python package": {python, "top/pkg/app.py", nil},
		"python stub": {workspace{
			"door.py":  "def open():\n    return 1\n",
			"door.pyi": "def open() -> int: ...\n",
			"other.py": "def open():\n    return 2\n",
			"main.py":  "from door import open\ndef run():\n    return open()\n",
		}, "main.py", []string{"door.py"}},
		"python stub alone": {workspace{
			"door.pyi": "def open() -> int: ...\n",
			"other.py": "def open():\n    return 2\n",
			"main.py":  "from door import open\ndef run():\n    return open()\n",
		}, "main.py", []string{"door.pyi"}},
		"perl large package":   {perl, "m.pl", nil},
		"go bare name":         {workspace{"p/a.go": "package p\nfunc f() int { return 1 }\n", "p/b.go": goCaller}, "p/b.go", []string{"p/a.go"}},
		"go missing bare name": {workspace{"p/a.go": "package p\nfunc u() int { return 1 }\n", "p/b.go": goCaller}, "p/b.go", nil},
		"lisp binding forms": {workspace{"a.lisp": "(defun f (x) x)\n(defun g (f) (let ((f 1) (y (f 2))) y))\n" +
			"(defun h () (flet ((f (x) x)) (f 1)))\n(defun k () (multiple-value-bind (f y) (f 1) y))\n"}, "a.lisp", nil},
	}
	out["vue script imports"] = identityFixture{workspace{"b.js": "export function f(){ return 1 }\n",
		"m.vue": "<script>import { f } from './b.js'\nfunction g(){ return f() }</script><script setup>function (</script>"}, "m.vue", nil}
	for _, form := range grammar.ImportForms {
		out[form.Lang+" "+form.Form+" import"] = identityFixture{form.Files(), form.Caller, nil}
	}
	routes := map[string]identityFixture{}
	for _, fx := range originRouteFixtures {
		for variant, files := range map[string]workspace{"plain": fx.files, "alias": fx.aliasFiles, "member": fx.memberFiles, "private": fx.nonExportFiles} {
			if len(files) != 0 {
				routes[fx.route+" "+fx.lang+" "+variant] = identityFixture{files, fx.callerFile, nil}
			}
		}
	}
	maps.Copy(out, routes)
	maps.Copy(out, goLayouts())
	maps.Copy(out, webLayouts())
	maps.Copy(out, crateLayouts())
	maps.Copy(out, dartLayouts())
	maps.Copy(out, swiftLayouts())
	// Module names turn separators into dots, so src/lib.x and src.lib.x can
	// share one. The second copy lies outside the caller's prefix.
	for name, fx := range routes {
		files := maps.Clone(fx.files)
		for file, text := range fx.files {
			if dir, base := path.Split(file); dir != "" && file != fx.caller {
				files[strings.TrimSuffix(dir, "/")+"."+base] = text
			}
		}
		if len(files) != len(fx.files) {
			out[name+" beside its dotted twin"] = identityFixture{files, fx.caller, nil}
		}
	}
	return out
}

type fullDefRow struct {
	id, name, qualifiedName, kind, path string
	line, col                           int64
	lang                                string
}

func definitionMultiset(t *testing.T, snap relation.Snapshot) map[fullDefRow]int {
	t.Helper()
	cols := schemaCols(t, "definitions")
	out := map[fullDefRow]int{}
	for _, row := range snap.Tables["definitions"] {
		p := reqString(t, row, cols, "path")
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

// resolutionReasonsByPath counts why the calls of each file are open.
func resolutionReasonsByPath(t *testing.T, snap relation.Snapshot) map[string]map[string]int {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	out := map[string]map[string]int{}
	for _, row := range snap.Tables["diagnostics"] {
		if optString(t, row, cols, "relation") != "calls" || reqString(t, row, cols, "stage") != "resolution" {
			continue
		}
		file, reason := optString(t, row, cols, "path"), reqString(t, row, cols, "reason")
		if file == "" || reason == "unknown_result_use" || reason == "partial_provider" {
			continue
		}
		if out[file] == nil {
			out[file] = map[string]int{}
		}
		out[file][reason] += int(reqInt64(t, row, cols, "sites"))
	}
	return out
}

// pathFacts is everything an analysis says about the calls and definitions
// written in one file.
type pathFacts struct {
	calls       map[typedCallRow]int
	definitions map[fullDefRow]int
	reasons     map[string]int
}

func factsAt(t *testing.T, snap relation.Snapshot, file string) pathFacts {
	t.Helper()
	defs := definitionMultiset(t, snap)
	maps.DeleteFunc(defs, func(d fullDefRow, _ int) bool { return d.path != file })
	return pathFacts{filterCallMultisetByPath(callRowMultiset(t, snap), file), defs, resolutionReasonsByPath(t, snap)[file]}
}

func (f pathFacts) equal(o pathFacts) bool {
	return maps.Equal(f.calls, o.calls) && maps.Equal(f.definitions, o.definitions) && maps.Equal(f.reasons, o.reasons)
}

// analyses answers for one inventory from its syntax, from stored facts and,
// for the caller alone, from a path prefix.
func analyses(t *testing.T, w workspace, caller string) (full relation.Snapshot, scoped map[string]relation.Snapshot) {
	t.Helper()
	stored := storedView(t, prefixView{workspace: w})
	load := func(label string, run func(*graph.Source) (relation.Snapshot, error)) relation.Snapshot {
		cache := graph.NewCacheWithBudget(nil)
		defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
		src := graph.NewSourceWithBudget(cache, stored, New(), nil)
		defer func() { testutil.FailErr(t, "close source", src.Close()) }()
		snap, err := run(src)
		testutil.FailErr(t, label, err)
		return snap
	}
	tables := []string{"calls", "definitions"}
	full = load("syntax", func(s *graph.Source) (relation.Snapshot, error) {
		return s.Load(t.Context(), append(tables, "nodes"))
	})
	return full, map[string]relation.Snapshot{
		"stored facts": load("stored facts", func(s *graph.Source) (relation.Snapshot, error) {
			snap, ok, err := s.LoadQuestion(t.Context(), tables, relation.Question{})
			if !ok && err == nil {
				t.Error("the stored facts do not answer")
			}
			return snap, err
		}),
		"path prefix": load("path prefix", func(s *graph.Source) (relation.Snapshot, error) {
			return s.LoadPrefix(t.Context(), append(tables, "nodes"), caller)
		}),
	}
}

// Syntax, stored facts and a path prefix read the same inventory,
// so they must resolve the same identities and give the same reasons, with
// every file present and with any one of them left out. Leaving a file out
// never adds a call.
func TestAnalysisModesAgreeOnIdentity(t *testing.T) {
	for name, fx := range identityFixtures() {
		t.Run(name, func(t *testing.T) {
			whole, scoped := analyses(t, fx.files, fx.caller)
			want := factsAt(t, whole, fx.caller)
			for mode, snap := range scoped {
				if got := factsAt(t, snap, fx.caller); !got.equal(want) {
					t.Errorf("%s: got %+v\nsyntax: %+v", mode, got, want)
				}
			}
			if fx.callees != nil {
				var got []string
				paths := defPathByID(t, whole)
				for call := range want.calls {
					got = append(got, paths[call.calleeID])
				}
				if slices.Sort(got); !slices.Equal(got, fx.callees) {
					t.Errorf("calls reach %v, want %v", got, fx.callees)
				}
			}
			for _, omitted := range slices.Sorted(maps.Keys(fx.files)) {
				if omitted == fx.caller || len(fx.files) > 32 && !strings.HasSuffix(omitted, "p00.pm") {
					continue
				}
				whole, scoped := analyses(t, oversizedCopy(fx.files, omitted), fx.caller)
				less := factsAt(t, whole, fx.caller)
				for call := range less.calls {
					if want.calls[call] == 0 {
						t.Errorf("leaving out %s added %+v", omitted, call)
					}
				}
				for mode, snap := range scoped {
					if got := factsAt(t, snap, fx.caller); !got.equal(less) {
						t.Errorf("%s without %s: got %+v\nsyntax: %+v", mode, omitted, got, less)
					}
				}
			}
		})
	}
}

// A definition keeps its identity and qualified name when only its own path
// is analyzed.
func TestPathAnalysisKeepsDefinitionIdentity(t *testing.T) {
	for name, fx := range identityFixtures() {
		t.Run(name, func(t *testing.T) {
			whole, _ := analyses(t, fx.files, fx.caller)
			cache := graph.NewCacheWithBudget(nil)
			defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
			src := graph.NewSourceWithBudget(cache, prefixView{workspace: fx.files}, New(), nil)
			defer func() { testutil.FailErr(t, "close source", src.Close()) }()
			for _, file := range slices.Sorted(maps.Keys(fx.files)) {
				snap, err := src.LoadPath(t.Context(), []string{"definitions"}, file)
				testutil.FailErr(t, "load "+file, err)
				if got, want := factsAt(t, snap, file).definitions, factsAt(t, whole, file).definitions; !maps.Equal(got, want) {
					t.Errorf("%s: got %+v\nsyntax: %+v", file, got, want)
				}
			}
		})
	}
}

// pathView lists single paths, but has no listing of its own for a prefix.
type pathView struct{ workspace }

func (v pathView) Lists(string) bool { return true }

func (v pathView) FilesAt(ctx context.Context, reads graph.Reads, paths ...string) ([]graph.File, error) {
	all, err := v.Files(ctx, reads)
	return graph.SelectFiles(all, paths), err
}

// everyThree orders n steps so that each three of them follow one another once.
func everyThree(n int) []int {
	order := []int{0, 0}
	seen := map[[3]int]bool{}
	for {
		last := [2]int(order[len(order)-2:])
		next := n - 1
		for next >= 0 && seen[[3]int{last[0], last[1], next}] {
			next--
		}
		if next < 0 {
			return order
		}
		seen[[3]int{last[0], last[1], next}] = true
		order = append(order, next)
	}
}

// A statement answers as it does alone whatever ran before it, also where a
// file outside its prefix makes a name ambiguous.
func TestIdentityIgnoresEarlierStatements(t *testing.T) {
	t.Parallel()
	fixtures := identityFixtures()
	fixtures["python module in two roots"] = identityFixture{workspace{
		"app/x.py":         "def f():\n    return 1\n",
		"pkg/src/app/x.py": "def f():\n    return 2\n",
		"pkg/src/main.py":  "from app.x import f\ndef g():\n    return f()\n",
	}, "pkg/src/main.py", nil}
	for name, fx := range fixtures {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			under, _, _ := strings.Cut(fx.caller, "/")
			statements := []func(*graph.Source) (relation.Snapshot, error){
				func(s *graph.Source) (relation.Snapshot, error) {
					return s.LoadPath(t.Context(), []string{"definitions"}, fx.caller)
				},
				func(s *graph.Source) (relation.Snapshot, error) {
					return s.LoadPrefix(t.Context(), []string{"definitions"}, under)
				},
				func(s *graph.Source) (relation.Snapshot, error) {
					return s.LoadPrefix(t.Context(), []string{"calls", "unresolved_calls"}, under)
				},
				func(s *graph.Source) (relation.Snapshot, error) {
					return s.Load(t.Context(), []string{"calls"})
				},
				func(s *graph.Source) (relation.Snapshot, error) {
					return s.Load(t.Context(), []string{"imports"})
				},
			}
			cache, parser := graph.NewCacheWithBudget(nil), New()
			defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
			for view, v := range map[string]graph.View{"paths": pathView{fx.files}, "prefixes": prefixView{workspace: fx.files}, "facts": storedView(t, prefixView{workspace: fx.files})} {
				answer := func(s *graph.Source, k int) string {
					snap, err := statements[k](s)
					testutil.FailErr(t, "load", err)
					return fmt.Sprint(snap.Tables)
				}
				open := func() *graph.Source { return graph.NewSourceWithBudget(cache, v, parser, nil) }
				var alone []string
				for k := range statements {
					s := open()
					alone = append(alone, answer(s, k))
					testutil.FailErr(t, "close source", s.Close())
				}
				s := open()
				for at, k := range everyThree(len(statements)) {
					if got := answer(s, k); got != alone[k] {
						t.Errorf("%s, step %d, statement %d: %.800s\nalone: %.800s", view, at, k, got, alone[k])
						break
					}
				}
				testutil.FailErr(t, "close source", s.Close())
			}
		})
	}
}
