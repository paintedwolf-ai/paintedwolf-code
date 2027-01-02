package definition

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/symbolsearch"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

type folder struct {
	catalog *sourcecatalog.Catalog
	root    projectroot.RootRef
	unsaved Unsaved
	// named are the declarations that the search by name finds on disk.
	named []symbolsearch.Match
	asked int
}

func (f *folder) SourceID() string                     { return "project" }
func (f *folder) BranchForRoot(string) sourcebranch.ID { return sourcebranch.Trunk }
func (f *folder) WorkspaceID() string                  { return "workspace" }
func (f *folder) SourceRoots() []projectroot.RootRef   { return []projectroot.RootRef{f.root} }

func newFolder(t *testing.T, files map[string]string) *folder {
	t.Helper()
	f := &folder{catalog: sourcecatalog.New(), root: projectroot.RootRef{ID: "root", Path: t.TempDir(), IsPrimary: true}}
	t.Cleanup(func() { testutil.FailErr(t, "close the shared syntax", f.catalog.Syntax.Close()) })
	for name, text := range files {
		full := filepath.Join(f.root.Path, filepath.FromSlash(name))
		testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "write "+name, os.WriteFile(full, []byte(text), 0o644))
	}
	testutil.FailErr(t, "list the folder", catalogtest.AwaitIndex(t.Context(), f.catalog, "project", sourcecatalog.Root{ID: f.root.ID, Path: f.root.Path}))
	return f
}

// ask puts the caret where "|" stands in a line of the file.
func (f *folder) ask(t *testing.T, path, marked, name string) Answer {
	t.Helper()
	before, after, _ := strings.Cut(marked, "|")
	text, open := f.unsaved.Text[path]
	if !open {
		raw, err := os.ReadFile(filepath.Join(f.root.Path, filepath.FromSlash(path)))
		testutil.FailErr(t, "read "+path, err)
		text = string(raw)
	}
	line := slices.Index(strings.Split(text, "\n"), before+after) + 1
	if line == 0 {
		t.Fatalf("%s has no line %q", path, before+after)
	}
	answer, err := Resolve(t.Context(), f.catalog, Question{
		Project: f, RootID: f.root.ID, Path: path, Name: name, Line: line,
		Column: len(utf16.Encode([]rune(before))) + 1, Unsaved: f.unsaved,
	}, func(_ context.Context, _ string, admits func(string, string, string) bool) (symbolsearch.Result, error) {
		f.asked++
		return symbolsearch.Result{Symbols: slices.DeleteFunc(slices.Clone(f.named), func(m symbolsearch.Match) bool {
			return !admits(m.RootID, m.Path, m.Name)
		})}, nil
	})
	testutil.FailErr(t, "resolve "+name, err)
	return answer
}

func paths(a Answer) []string {
	var out []string
	for _, c := range a.Candidates {
		out = append(out, c.Path)
	}
	return out
}

func expect(t *testing.T, a Answer, want ...string) {
	t.Helper()
	if got := paths(a); !slices.Equal(got, want) {
		t.Fatalf("the name leads to %q, want %q", got, want)
	}
}

func TestANameLeadsToWhatItRefersTo(t *testing.T) {
	f := newFolder(t, map[string]string{
		"shop/cart.py":     "from billing.price import total\n\nprint(\"\U0001f6d2\", total(), other())\n\ndef other(): return 2\n",
		"shop/total.py":    "def total(): return 0\n",
		"billing/price.py": "\n\ndef total(): return 1\n",
		"bin/bill":         "#!/usr/bin/env python3\nfrom billing.price import total\ntotal()\n",
	})
	a := f.ask(t, "shop/cart.py", "print(\"\U0001f6d2\", |total(), other())", "total")
	expect(t, a, "billing/price.py")
	want := Candidate{RootID: "root", Path: "billing/price.py", Line: 3, Kind: projectsource.SourceSymbolKindFunction, Snippet: "def total(): return 1"}
	if a.Candidates[0] != want || a.Truncated {
		t.Fatalf("answer = %+v, want %+v", a, want)
	}
	expect(t, f.ask(t, "shop/cart.py", "print(\"\U0001f6d2\", total(), |other())", "other"), "shop/cart.py")
	expect(t, f.ask(t, "shop/cart.py", "from billing.price import |total", "total"), "billing/price.py")
	expect(t, f.ask(t, "bin/bill", "|total()", "total"), "billing/price.py")
	if f.asked != 0 {
		t.Fatalf("%d names that the source decides were searched by name", f.asked)
	}
}

func TestUnsavedTextDecidesWhereANameLeads(t *testing.T) {
	f := newFolder(t, map[string]string{
		"main.py":  "from first import run\nrun()\n",
		"first.py": "def run(): return 1\n",
	})
	f.unsaved.Text = map[string]string{
		"main.py":   "from second import run\n\nrun()\n",
		"second.py": "\ndef run(): return 2\n",
	}
	a := f.ask(t, "main.py", "|run()", "run")
	expect(t, a, "second.py")
	if a.Candidates[0].Line != 2 {
		t.Fatalf("line = %d, want the unsaved one", a.Candidates[0].Line)
	}
}

func TestAnUndecidedNameLeadsToEveryDeclarationOfIt(t *testing.T) {
	f := newFolder(t, map[string]string{"app/view.py": "def show(page):\n    page.draw()\n"})
	match := func(path string, line int) symbolsearch.Match {
		return symbolsearch.Match{RootID: "root", Path: path, Name: "draw", Line: line, Kind: projectsource.SourceSymbolKindMethod}
	}
	f.named = []symbolsearch.Match{match("a/far/away.py", 1), match("z.py", 1), match("app/view.py", 90), match("app/next.py", 4), match("app/view.py", 5), match("open.py", 7), match("closed.py", 7)}
	f.unsaved = Unsaved{
		Text:   map[string]string{"open.py": "class A:\n    def draw(self): pass\n", "note.md": "# draw\n"},
		Unread: []string{"closed.py"},
	}
	a := f.ask(t, "app/view.py", "    page.|draw()", "draw")
	expect(t, a, "app/view.py", "app/view.py", "app/next.py", "open.py", "z.py", "a/far/away.py")
	if a.Candidates[0].Line != 5 || a.Candidates[3].Line != 2 {
		t.Fatalf("candidates = %+v, want the nearest line first and the unsaved one", a.Candidates)
	}
	if !a.Truncated {
		t.Fatal("a document that was not read can hold a further declaration")
	}
}

// One reader's right to a file does not follow from another reader's parse.
func TestAFileTheReaderCannotReadLeavesTheNameUndecided(t *testing.T) {
	f := newFolder(t, map[string]string{
		"main.py":   "from secret import run\nrun()\n",
		"secret.py": "def run(): return 1\n",
	})
	expect(t, f.ask(t, "main.py", "|run()", "run"), "secret.py")
	testutil.FailErr(t, "close the file", os.Chmod(filepath.Join(f.root.Path, "secret.py"), 0))
	expect(t, f.ask(t, "main.py", "|run()", "run"))
	if f.asked != 1 {
		t.Fatalf("searches by name = %d, want 1", f.asked)
	}
}

// parsedElsewhere is another reader's view, which must not need the text again.
type parsedElsewhere struct{ *projectView }

func (parsedElsewhere) Identity() graph.Identity {
	return graph.Identity{RootID: "root", Label: "chat", SnapshotID: "turn", Visibility: "chat"}
}

func (parsedElsewhere) Read(context.Context, graph.File) ([]byte, error) {
	return nil, errors.New("the file was parsed twice")
}

func TestAFileParsedForThePersonServesTheChat(t *testing.T) {
	f := newFolder(t, map[string]string{
		"main.py": "from lib import run\nrun()\n",
		"lib.py":  "def run(): return 1\n",
	})
	expect(t, f.ask(t, "main.py", "|run()", "run"), "lib.py")
	view := parsedElsewhere{&projectView{catalog: f.catalog, project: f, root: f.root, asked: "main.py"}}
	source := graph.NewSourceWithBudget(f.catalog.Syntax, view, sourceparse.New(), nil)
	defer func() { testutil.FailErr(t, "close source", source.Close()) }()
	snap, err := source.Load(t.Context(), []string{"calls"})
	testutil.FailErr(t, "read the calls", err)
	if len(snap.Tables["calls"]) != 1 {
		t.Fatalf("calls = %v, want the one call", snap.Tables["calls"])
	}
}

func TestAPlaceThatNoLongerHoldsTheNameIsUndecided(t *testing.T) {
	q := Question{Path: "a.py", Name: "run", Line: 2}
	for _, test := range []struct {
		text         string
		column, want int
	}{
		{"\nrun()", 0, 1}, {"\nrunner(run)", 0, 8}, {"\nrunner(run)", 8, 8}, {"\nrunner(run)", 7, 0},
		{"\n\U0001f6d2run", 3, 5}, {"\nrunner", 0, 0}, {"run", 1, 0}, {"\nrun", 40, 0},
	} {
		q.Column = test.column
		at, ok := q.place(test.text)
		if ok != (test.want > 0) || at.Column != test.want {
			t.Errorf("place in %q at %d = %+v, want column %d", test.text, test.column, at, test.want)
		}
	}
}

type interruptedListing struct {
	paths []sourcecatalog.Entry
	stop  int
}

func (r *interruptedListing) FilePage(_ context.Context, _ sourcecatalog.FileScope, after string, limit int) ([]sourcecatalog.Entry, error) {
	if r.stop == 0 {
		return nil, os.ErrPermission
	}
	r.stop--
	if after == "" {
		return r.paths[:limit], nil
	}
	return r.paths[limit:], nil
}

func (r *interruptedListing) Coverage(context.Context) (sourcecatalog.IndexCoverage, error) {
	if r.stop == 0 {
		return sourcecatalog.IndexCoverage{}, os.ErrPermission
	}
	return sourcecatalog.IndexCoverage{DiscoveryComplete: true}, nil
}

func TestListingHoldsEveryReadablePageButRequiresProofOfTheWhole(t *testing.T) {
	const size = sourcecatalog.TreeFilePageLimit
	files := make([]sourcecatalog.Entry, size+1)
	for i := range files {
		files[i].Path = fmt.Sprintf("%06d.go", i)
	}
	for pages, want := range []int{0, size, size + 1, size + 1} {
		v := &projectView{entries: map[string]sourcecatalog.Entry{}}
		complete := v.list(t.Context(), &interruptedListing{paths: files, stop: pages})
		if complete != (pages == 3) || len(v.entries) != want {
			t.Errorf("after %d operations, complete=%t entries=%d, want complete=%t entries=%d", pages, complete, len(v.entries), pages == 3, want)
		}
	}
}
