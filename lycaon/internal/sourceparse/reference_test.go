package sourceparse

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// callDifferences are the languages whose notes and graph differ on purpose.
var callDifferences = map[string]string{
	"html":   "The relations of an HTML file describe the document. Notes also show the calls in its scripts.",
	"promql": "PromQL cannot declare a function, so a note about a call would lead nowhere.",
}

// nearView names files without reading them, and records what is read.
type nearView struct {
	workspace
	mu   *sync.Mutex
	read map[string]bool
}

func newNearView(w workspace) nearView { return nearView{w, &sync.Mutex{}, map[string]bool{}} }

func (v nearView) Paths(ctx context.Context) ([]graph.File, error) {
	files, err := v.Files(ctx, nil)
	for i := range files {
		files[i].Digest, files[i].Size = "", 0
	}
	return files, err
}

func (v nearView) FilesAt(ctx context.Context, reads graph.Reads, paths ...string) ([]graph.File, error) {
	all, err := v.Files(ctx, reads)
	return graph.SelectFiles(all, paths), err
}

func (v nearView) Mentioning(_ context.Context, files []graph.File, word string) ([]graph.File, error) {
	return slices.DeleteFunc(slices.Clone(files), func(f graph.File) bool {
		return !strings.Contains(strings.ToLower(v.workspace[f.Path]), strings.ToLower(word))
	}), nil
}

func (v nearView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.read[f.Path] = true
	return v.workspace.Read(ctx, f)
}

func refers(t *testing.T, view graph.View, at graph.Place) []graph.Declared {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	src := graph.NewSourceWithBudget(cache, view, New(), nil)
	defer func() { testutil.FailErr(t, "close source", src.Close()) }()
	found, err := src.Refers(t.Context(), at)
	testutil.FailErr(t, "bind the name at a place", err)
	return found
}

// calledPlace is where a call spells the last word of its callee.
type calledPlace struct {
	graph.Place
	site string
}

// placesOf finds the callee's name in the text of every call site of a file.
// The arguments of a Dart call follow the name.
func placesOf(t *testing.T, w workspace, snap relation.Snapshot, file string) []calledPlace {
	t.Helper()
	text := w[file]
	spelled := map[string]string{}
	cols := schemaCols(t, "refs")
	for _, row := range snap.Tables["refs"] {
		if reqString(t, row, cols, "path") == file {
			name := optString(t, row, cols, "name")
			spelled[reqString(t, row, cols, "id")] = name[strings.LastIndexAny(name, ".:/\\")+1:]
		}
	}
	word := func(c rune) bool { return c == '_' || unicode.IsLetter(c) || unicode.IsDigit(c) }
	var out []calledPlace
	cols = schemaCols(t, "nodes")
	for _, row := range snap.Tables["nodes"] {
		id := reqString(t, row, cols, "id")
		name := spelled[id]
		if name == "" {
			continue
		}
		start, end := int(reqInt64(t, row, cols, "start_byte")), int(reqInt64(t, row, cols, "end_byte"))
		at := -1
		if filekind.LanguageForPath(file) == "dart" {
			at = strings.LastIndex(text[:start], name)
		} else {
			for from := start; at < 0 && from < end; {
				i := strings.Index(text[from:end], name)
				if i < 0 {
					break
				}
				from += i + len(name)
				before, _ := utf8.DecodeLastRuneInString(text[:from-len(name)])
				after, _ := utf8.DecodeRuneInString(text[from:])
				if !word(before) && !word(after) {
					at = from - len(name)
				}
			}
		}
		if at < 0 {
			continue
		}
		line := 1 + strings.Count(text[:at], "\n")
		out = append(out, calledPlace{graph.Place{Path: file, Line: line, Column: at - strings.LastIndex(text[:at], "\n")}, id})
	}
	return out
}

func referenceFixtures(t *testing.T) map[string]identityFixture {
	out := identityFixtures()
	for lang, sources := range callSources(t) {
		for _, s := range sources {
			out[lang+" "+s.name] = identityFixture{workspace{s.path: s.text}, s.path, nil}
		}
	}
	for _, p := range partialFiles {
		for file := range p.files {
			out["partial "+file] = identityFixture{p.files, file, nil}
		}
	}
	return out
}

// What the calls relation proves about a call is what the name of the callee
// refers to when it is asked for by its place, and a place never names a
// function that the relation ruled out. Both hold whether the view lists
// every file with its digest or names files first.
func TestAPlaceAndTheCallsRelationNameOneDeclaration(t *testing.T) {
	t.Parallel()
	resolved := map[string]int{}
	var mu sync.Mutex
	t.Run("languages", func(t *testing.T) {
		for name, fx := range referenceFixtures(t) {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				cache := graph.NewCacheWithBudget(nil)
				defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
				src := graph.NewSourceWithBudget(cache, fx.files, New(), nil)
				defer func() { testutil.FailErr(t, "close source", src.Close()) }()
				snap, err := src.Load(t.Context(), []string{"calls", "refs", "definitions", "nodes", "call_candidates"})
				testutil.FailErr(t, "load calls", err)
				declared := map[string]graph.Declared{}
				cols := schemaCols(t, "nodes")
				kinds := map[string]string{}
				defs := schemaCols(t, "definitions")
				for _, row := range snap.Tables["definitions"] {
					kinds[reqString(t, row, defs, "id")] = reqString(t, row, defs, "kind")
				}
				for _, row := range snap.Tables["nodes"] {
					id := reqString(t, row, cols, "id")
					path := reqString(t, row, cols, "path")
					declared[id] = graph.Declared{Path: path, Text: fx.files[path], Name: optString(t, row, cols, "name"), Kind: kinds[id],
						Start: int(reqInt64(t, row, cols, "start_byte")), End: int(reqInt64(t, row, cols, "end_byte")),
						Line: int(reqInt64(t, row, cols, "line")), Column: int(reqInt64(t, row, cols, "col"))}
				}
				want := map[string][]graph.Declared{}
				cols = schemaCols(t, "calls")
				for _, row := range snap.Tables["calls"] {
					id := reqString(t, row, cols, "site_id")
					want[id] = []graph.Declared{declared[reqString(t, row, cols, "callee_id")]}
				}
				for _, place := range placesOf(t, fx.files, snap, fx.caller) {
					one, proven := want[place.site]
					for view, got := range map[string][]graph.Declared{
						"every file listed": refers(t, fx.files, place.Place),
						"files named first": refers(t, newNearView(fx.files), place.Place),
					} {
						if proven && !slices.Equal(got, one) {
							t.Errorf("%s: %+v refers to %+v, and calls says %+v", view, place.Place, got, one)
						}
					}
					if proven {
						mu.Lock()
						resolved[filekind.LanguageForPath(fx.caller)]++
						mu.Unlock()
					}
				}
			})
		}
	})
	for _, lang := range filekind.SupportedLanguages() {
		if resolved[lang] == 0 && grammar.Calls[lang] != "" && callDifferences[lang] == "" {
			t.Errorf("no resolved call of %s was asked for by its place", lang)
		}
	}
}

// The name an import binds refers to the member it names, for every import
// form the graph binds.
func TestAnImportedNameRefersToItsMember(t *testing.T) {
	t.Parallel()
	for _, form := range grammar.ImportForms {
		if form.Form != "named" || !importBinds(t, form) {
			continue
		}
		t.Run(form.Lang, func(t *testing.T) {
			w := workspace{form.Provider: form.ProviderText, form.Caller: form.CallerText}
			// The import comes before every use.
			at := -1
			for i := range form.CallerText {
				rest := form.CallerText[i:]
				isWord := func(c byte) bool { return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
				if strings.HasPrefix(rest, form.Member) && (i == 0 || !isWord(form.CallerText[i-1])) && len(rest) > len(form.Member) && !isWord(rest[len(form.Member)]) {
					at = i
					break
				}
			}
			line := 1 + strings.Count(form.CallerText[:at], "\n")
			got := refers(t, newNearView(w), graph.Place{Path: form.Caller, Line: line, Column: at - strings.LastIndex(form.CallerText[:at], "\n")})
			if len(got) != 1 || got[0].Path != form.Provider || got[0].Name != form.Member {
				t.Fatalf("imported %s refers to %+v", form.Member, got)
			}
		})
	}
}

// A nearer function of the same name does not stand in for the one imported,
// and only files that can decide the name are read.
func TestANameIsDecidedByWhatItRefersTo(t *testing.T) {
	t.Parallel()
	w := workspace{
		"app/near.py":   "def f():\n    return 'near'\n",
		"lib/far.py":    "def f():\n    return 'far'\n",
		"app/caller.py": "from lib.far import f\n\ndef g():\n    note = 'f is only text here'\n    return f()\n",
	}
	for i := range 40 {
		w[strings.Repeat("x", i+1)+".py"] = "def f():\n    return 0\n"
	}
	view := newNearView(w)
	got := refers(t, view, graph.Place{Path: "app/caller.py", Line: 5, Column: 12})
	if len(got) != 1 || got[0].Path != "lib/far.py" || got[0].Line != 1 {
		t.Fatalf("f refers to %+v", got)
	}
	if read := slices.Sorted(maps.Keys(view.read)); !slices.Equal(read, []string{"app/caller.py", "lib/far.py"}) {
		t.Fatalf("read %v", read)
	}
	if got := refers(t, newNearView(w), graph.Place{Path: "app/caller.py", Line: 4, Column: 13}); len(got) != 0 {
		t.Fatalf("a word in a text refers to %+v", got)
	}
}

// Document languages answer with the node their own references resolve to.
func TestADocumentReferenceNamesItsTarget(t *testing.T) {
	t.Parallel()
	for lang, fx := range map[string]struct {
		files  workspace
		at     graph.Place
		target string
		line   int
	}{
		"yaml":  {workspace{"a.yaml": "base: &b\n  x: 1\nuse: *b\n"}, graph.Place{Path: "a.yaml", Line: 3, Column: 7}, "a.yaml", 1},
		"hcl":   {workspace{"m/a.tf": "locals {\n  zone = 1\n}\n", "m/b.tf": "output \"o\" {\n  value = local.zone\n}\n", "z.tf": "locals {\n  zone = 2\n}\n"}, graph.Place{Path: "m/b.tf", Line: 2, Column: 17}, "m/a.tf", 2},
		"proto": {workspace{"a.proto": "syntax = \"proto3\";\nmessage A {}\n", "b.proto": "syntax = \"proto3\";\nimport \"a.proto\";\nmessage B { A a = 1; }\n"}, graph.Place{Path: "b.proto", Line: 3, Column: 13}, "a.proto", 2},
	} {
		t.Run(lang, func(t *testing.T) {
			got := refers(t, newNearView(fx.files), fx.at)
			if len(got) != 1 || got[0].Path != fx.target || got[0].Line != fx.line {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

type changingTarget struct {
	nearView
	replacement string
}

func (v changingTarget) Read(ctx context.Context, file graph.File) ([]byte, error) {
	data, err := v.nearView.Read(ctx, file)
	if file.Path == "first.py" {
		if v.replacement == "" {
			delete(v.workspace, file.Path)
		} else {
			v.workspace[file.Path] = v.replacement
		}
	}
	return data, err
}

func TestDeclarationCarriesTheSourceThatDecidedItsLocation(t *testing.T) {
	const original = "\ndef run(): return 1\n"
	for _, next := range []string{"", "def run(): return 3\n"} {
		w := workspace{"main.py": "from first import run\nrun()\n", "first.py": original, "second.py": "def run(): return 2\n"}
		found := refers(t, changingTarget{newNearView(w), next}, graph.Place{Path: "main.py", Line: 2, Column: 1})
		if w["first.py"] != next || len(found) != 1 || found[0].Path != "first.py" || found[0].Line != 2 || found[0].Text != original {
			t.Errorf("replacing the file by %q left a different declaration: %+v", next, found)
		}
	}
}
