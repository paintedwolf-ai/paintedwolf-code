package sourceparse

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

var everyFile = graph.UseLimit{Files: 1000, Bytes: 1 << 30}

func askUses(t *testing.T, view graph.View, ask func(*graph.Source) (graph.Uses, error)) graph.Uses {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	src := graph.NewSourceWithBudget(cache, view, New(), nil)
	defer func() { testutil.FailErr(t, "close source", src.Close()) }()
	uses, err := ask(src)
	testutil.FailErr(t, "ask for the uses", err)
	return uses
}

func usesOf(t *testing.T, view graph.View, at graph.Place, limit graph.UseLimit) graph.Uses {
	t.Helper()
	return askUses(t, view, func(s *graph.Source) (graph.Uses, error) { return s.Uses(t.Context(), at, limit) })
}

func usesOfRemoved(t *testing.T, view graph.View, file, name string) graph.Uses {
	t.Helper()
	return askUses(t, view, func(s *graph.Source) (graph.Uses, error) {
		return s.UsesOfRemoved(t.Context(), file, name, everyFile)
	})
}

func kindAt(uses graph.Uses, at graph.Place) (graph.UseKind, bool) {
	i := slices.IndexFunc(uses.Places, func(u graph.Use) bool { return u.Place == at })
	if i < 0 {
		return 0, false
	}
	return uses.Places[i].Kind, true
}

// Asking for the uses of one declaration gives the calls that reading every
// file proves for it, says so where a call of its name is undecided, and
// leaves out a call proven to run another one.
func TestUsesAgreeWithTheFullReading(t *testing.T) {
	t.Parallel()
	proven := map[string]int{}
	var mu sync.Mutex
	t.Run("languages", func(t *testing.T) {
		for name, fx := range referenceFixtures(t) {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				checkUses(t, fx.files, func(lang string) {
					mu.Lock()
					proven[lang]++
					mu.Unlock()
				})
			})
		}
	})
	for _, lang := range filekind.SupportedLanguages() {
		if proven[lang] == 0 && grammar.Calls[lang] != "" && callDifferences[lang] == "" {
			t.Errorf("no proven call of %s was asked for from its declaration", lang)
		}
	}
}

func checkUses(t *testing.T, files workspace, proved func(lang string)) {
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	src := graph.NewSourceWithBudget(cache, files, New(), nil)
	defer func() { testutil.FailErr(t, "close source", src.Close()) }()
	snap, err := src.Load(t.Context(), []string{"calls", "refs", "definitions", "nodes"})
	testutil.FailErr(t, "load calls", err)
	callee := map[string]string{}
	cols := schemaCols(t, "calls")
	for _, row := range snap.Tables["calls"] {
		callee[reqString(t, row, cols, "site_id")] = reqString(t, row, cols, "callee_id")
	}
	var sites []calledPlace
	for file := range files {
		sites = append(sites, placesOf(t, files, snap, file)...)
	}
	cols = schemaCols(t, "definitions")
	for _, row := range snap.Tables["definitions"] {
		if reqString(t, row, cols, "kind") == "module" {
			continue
		}
		id, file, name := reqString(t, row, cols, "id"), reqString(t, row, cols, "path"), reqString(t, row, cols, "name")
		at := graph.Place{Path: file, Line: int(reqInt64(t, row, cols, "line")), Column: int(reqInt64(t, row, cols, "col"))}
		uses := usesOf(t, newNearView(files), at, everyFile)
		if listed := usesOf(t, files, at, everyFile); !sameUses(listed, uses) {
			t.Errorf("%s in %s: files named first give %+v, every file listed gives %+v", name, file, uses.Places, listed.Places)
		}
		for _, site := range sites {
			kind, used := kindAt(uses, site.Place)
			runs, decided := callee[site.site]
			switch {
			case runs == id:
				if !used || kind != graph.UseCalls {
					t.Errorf("%s in %s: the call at %+v is missing from %+v", name, file, site.Place, uses.Places)
				}
				proved(filekind.LanguageForPath(file))
			case used && kind == graph.UseCalls:
				t.Errorf("%s in %s: %+v is not a call of it", name, file, site.Place)
			case used && decided:
				t.Errorf("%s in %s: %+v runs another declaration", name, file, site.Place)
			}
		}
	}
}

func sameUses(a, b graph.Uses) bool {
	order := func(x, y graph.Use) int {
		if c := strings.Compare(x.Path, y.Path); c != 0 {
			return c
		}
		if x.Line != y.Line {
			return x.Line - y.Line
		}
		return x.Column - y.Column
	}
	slices.SortStableFunc(a.Places, order)
	slices.SortStableFunc(b.Places, order)
	return a.Outcome == b.Outcome && slices.Equal(a.Places, b.Places)
}

// barrel re-exports a function under another name, so its last caller never
// says the declared one.
var barrel = workspace{
	"lib/total.ts":  "export function total() { return 1 }\n",
	"lib/index.ts":  "export { total as sum } from './total'\n",
	"app/cart.ts":   "import { sum } from '../lib/index'\nexport function pay() { return sum() }\n",
	"app/other.ts":  "function sum() { return 2 }\nexport function pay() { return sum() }\n",
	"app/table.ts":  "import { total } from '../lib/total'\nexport const handlers = [total]\n",
	"app/method.ts": "export function show(x) { return x.total() }\n",
	"app/note.ts":   "// total is only a word here\nexport const y = 1\n",
}

func TestUsesFollowAnotherNameAndShowWhatStaysOpen(t *testing.T) {
	uses := usesOf(t, newNearView(barrel), graph.Place{Path: "lib/total.ts", Line: 1, Column: 8}, everyFile)
	want := map[string]graph.UseKind{"app/cart.ts": graph.UseCalls, "app/method.ts": graph.UseMayCall, "app/table.ts": graph.UseNames}
	got := map[string]graph.UseKind{}
	for _, use := range uses.Places {
		if _, twice := got[use.Path]; twice {
			t.Errorf("%s is given twice", use.Path)
		}
		got[use.Path] = use.Kind
	}
	if uses.Outcome != graph.UsesReadWhole || len(got) != len(want) {
		t.Fatalf("uses = %+v", uses)
	}
	for file, kind := range want {
		if got[file] != kind {
			t.Errorf("%s gives %v, want %v", file, got[file], kind)
		}
	}
}

func TestUsesBeyondTheLimitAreNeverCalledWhole(t *testing.T) {
	files := workspace{
		"lib/a.py":  "def run():\n    return 1\n",
		"app/b.py":  "from lib.a import run\ndef g():\n    return run()\n",
		"far/c1.py": "def g(x):\n    return x.run()\n",
		"far/c2.py": "def g(x):\n    return x.run()\n",
	}
	at := graph.Place{Path: "lib/a.py", Line: 1, Column: 1}
	near := usesOf(t, newNearView(files), at, graph.UseLimit{Files: 2, Bytes: 1 << 20})
	if near.Outcome != graph.UsesReadInPart || near.Mentioning != 4 || len(near.Places) != 1 || near.Places[0].Path != "app/b.py" {
		t.Fatalf("within the limit = %+v", near)
	}
	view := newNearView(files)
	none := usesOf(t, view, at, graph.UseLimit{Files: 1, Bytes: 1 << 20})
	if none.Outcome != graph.UsesTooMany || len(none.Places) != 0 || view.read["app/b.py"] {
		t.Fatalf("beyond the limit = %+v, read %v", none, view.read)
	}
}

func TestABrokenFileThatSaysTheNameLeavesTheAnswerOpen(t *testing.T) {
	files := workspace{
		"a.py": "def run():\n    return 1\n",
		"b.py": "from a import run\ndef g(:\n    return run(\n",
	}
	at := graph.Place{Path: "a.py", Line: 1, Column: 1}
	if uses := usesOf(t, newNearView(files), at, everyFile); uses.Outcome != graph.UsesReadInPart || uses.Partial != 1 {
		t.Fatalf("uses = %+v", uses)
	}
	files["b.py"] = "def g(:\n    return 1\n"
	if uses := usesOf(t, newNearView(files), at, everyFile); uses.Outcome != graph.UsesReadWhole || len(uses.Places) != 0 {
		t.Fatalf("a broken file without the name = %+v", uses)
	}
}

func TestAPlaceWithoutADeclarationCannotBeAsked(t *testing.T) {
	if uses := usesOf(t, newNearView(barrel), graph.Place{Path: "app/note.ts", Line: 1, Column: 1}, everyFile); uses.Outcome != graph.UsesUnknown || len(uses.Places) != 0 {
		t.Fatalf("uses = %+v", uses)
	}
}

// A function that is removed leaves behind the calls that ran it, whether its
// file stays or goes. Every import form that binds a call is asked.
func TestCallsOfARemovedFunctionAreFound(t *testing.T) {
	t.Parallel()
	for _, form := range grammar.ImportForms {
		if form.Form != "named" || !importBinds(t, form) {
			continue
		}
		t.Run(form.Lang, func(t *testing.T) {
			before := workspace{form.Provider: form.ProviderText, form.Caller: form.CallerText}
			renamed := workspace{form.Provider: strings.ReplaceAll(form.ProviderText, form.Member, "somethingElse"), form.Caller: form.CallerText}
			for state, after := range map[string]workspace{"renamed": renamed, "deleted": {form.Caller: form.CallerText}} {
				uses := usesOfRemoved(t, newNearView(after), form.Provider, form.Member)
				if !slices.ContainsFunc(uses.Places, func(u graph.Use) bool { return u.Path == form.Caller && u.Kind != graph.UseNames }) {
					t.Errorf("%s: the call left behind is missing from %+v", state, uses)
				}
			}
			if uses := usesOfRemoved(t, newNearView(before), form.Provider, form.Member); slices.ContainsFunc(uses.Places, func(u graph.Use) bool { return u.Kind == graph.UseCalls }) {
				t.Errorf("a call that still finds its function counts as left behind: %+v", uses)
			}
		})
	}
}

func TestACallThatFindsAnotherFunctionIsNotLeftBehind(t *testing.T) {
	files := workspace{
		"a.py":     "def g():\n    return run()\n",
		"b.py":     "from a import run\ndef h():\n    return run()\n",
		"c.py":     "from other import run\ndef h():\n    return run()\n",
		"other.py": "def run():\n    return 2\n",
	}
	uses := usesOfRemoved(t, newNearView(files), "a.py", "run")
	var calls []string
	for _, use := range uses.Places {
		if use.Kind != graph.UseCalls {
			t.Errorf("undecided: %+v", use)
		}
		calls = append(calls, use.Path)
	}
	slices.Sort(calls)
	if uses.Outcome != graph.UsesReadWhole || !slices.Equal(calls, []string{"a.py", "b.py"}) {
		t.Fatalf("uses = %+v", uses)
	}
}
