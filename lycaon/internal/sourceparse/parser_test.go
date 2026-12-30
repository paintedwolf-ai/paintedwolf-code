package sourceparse

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
	ts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

var embeddedSpans = map[string]string{"event_handler": "f()", "script_setup": "function f(){}"}

func TestGrammarRoutingAndOwnedRanges(t *testing.T) {
	p := New()
	ctx, parses := countParses(t.Context())
	seen := []string{}
	for _, tc := range grammar.Samples {
		seen = append(seen, tc.Lang)
		t.Run(tc.Lang, func(t *testing.T) {
			if got := filekind.LanguageForPath(tc.Path); got != tc.Lang {
				t.Fatalf("path routes to %q", got)
			}
			src := []byte(tc.Text)
			syn, err := p.Parse(ctx, graph.File{Path: tc.Path, Lang: tc.Lang}, src)
			if err != nil {
				testutil.FailErr(t, "project syntax", err)
			}
			if syn.Malformed || len(syn.Nodes) < 2 {
				t.Errorf("invalid parse: %+v", syn)
			}
			if tc.Lang == "vue" {
				for field, want := range embeddedSpans {
					if !slices.ContainsFunc(syn.Nodes, func(n graph.Node) bool { return n.Field == field && tc.Text[n.Start:n.End] == want }) {
						t.Errorf("missing embedded span %s", field)
					}
				}
			}
			for i, node := range syn.Nodes {
				if node.Start < 0 || node.End > len(src) || node.Start > node.End || node.Line < 1 || node.Column < 1 || node.Parent >= i || (node.Parent < 0) != (i == 0) {
					t.Fatalf("bad syntax range: %+v", node)
				}
				if i > 0 {
					parent := syn.Nodes[node.Parent]
					if node.Start < parent.Start || node.End > parent.End {
						t.Fatalf("child escaped parent: %+v, %+v", node, parent)
					}
				}
			}
		})
	}
	slices.Sort(seen)
	if !slices.Equal(seen, filekind.SupportedLanguages()) {
		t.Errorf("grammar inventory differs: %v", seen)
	}
	if parses.Load() != uint64(len(seen)+len(embeddedSpans)) {
		t.Errorf("parse count %d for %d inputs", parses.Load(), len(seen))
	}
}

func TestSingleParseForDefinitionAndBody(t *testing.T) {
	p := New()
	counted, parses := countParses(t.Context())
	f := graph.File{Path: "sample.py", Lang: "python"}
	src := []byte("def greet(x):\n    return say(x)\n")
	syn, err := p.Parse(counted, f, src)
	if err != nil {
		testutil.FailErr(t, "project syntax", err)
	}
	call := slices.ContainsFunc(syn.Nodes, func(n graph.Node) bool { return n.Kind == "call" && string(src[n.Start:n.End]) == "say(x)" })
	tag := slices.ContainsFunc(syn.Declarations, func(d graph.Declaration) bool { return d.Name == "greet" && d.Start == 0 && d.End >= len(src)-1 })
	if !call || !tag || parses.Load() != 1 {
		t.Fatalf("expected one shared definition and body parse: %+v", syn)
	}
	ctx, cancel := context.WithCancel(counted)
	cancel()
	if _, err := p.Parse(ctx, f, src); !errors.Is(err, context.Canceled) || parses.Load() != 1 {
		t.Fatalf("canceled work parsed: %v", err)
	}
}

func TestConcurrentTagReaderAndGraphShareOneTree(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New()
		entry := grammars.DetectLanguageByName("python")
		release := make(chan struct{})
		tsparsetest.AtStart(t, entry.Language(), func() { <-release })
		counted, parses := countParses(t.Context())
		ctx := p.Scope(counted)
		f := graph.File{Path: "sample.py", Lang: "python"}
		src := []byte("def one():\n    return 1\n")
		var tags repomap.FileTagOutcome
		var syn graph.Syntax
		var err, tagErr error
		go func() {
			tagErr = repomap.BorrowFacts(ctx, *entry, src, func(_ *ts.Tree, facts repomap.TreeFacts) error {
				tags = facts.FileTags(f.Path, entry.Name, src)
				return nil
			})
		}()
		go func() { syn, err = p.Parse(ctx, f, src) }()
		synctest.Wait()
		close(release)
		synctest.Wait()
		testutil.FailErr(t, "project graph", err)
		testutil.FailErr(t, "borrow tags", tagErr)
		if parses.Load() != 1 || len(syn.Declarations) != 1 || len(tags.Tags) != 1 || tags.Tags[0].Name != "one" {
			t.Fatalf("wanted a single shared parse with definition: %d %+v %+v", parses.Load(), syn, tags)
		}
	})
}

func TestPrepareParsersDeduplicatesAndHonorsCancel(t *testing.T) {
	p := New()
	files := []graph.File{
		{Path: "a.go", Lang: "go"},
		{Path: "b.go", Lang: "go"},
		{Path: "c.py", Lang: "python"},
		{Path: "unknown.xyz", Lang: "unknown"},
	}
	if err := p.PrepareParsers(t.Context(), files); err != nil {
		t.Fatalf("PrepareParsers: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := p.PrepareParsers(ctx, files); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled PrepareParsers = %v, want context.Canceled", err)
	}
}

func TestRejectConflictingRouting(t *testing.T) {
	ctx, parses := countParses(t.Context())
	_, err := New().Parse(ctx, graph.File{Path: "sample.ts", Lang: "python"}, []byte("pass"))
	if err == nil || parses.Load() != 0 {
		t.Fatalf("accepted conflicting grammar: %v", err)
	}
}

func TestCairoModuleBoundary(t *testing.T) {
	parser := New()
	modules := []struct{ path, text, kind, target string }{
		{"a.cairo", "fn f() -> felt252 { 1 }\n", "function_definition", "fn f() -> felt252 { 1 }"},
		{"b.cairo", "use a::f;\nfn g() -> felt252 { f() }\n", "scoped_identifier", "a::f"},
	}
	for _, m := range modules {
		syn, err := parser.Parse(t.Context(), graph.File{Path: m.path, Lang: "cairo"}, []byte(m.text))
		testutil.FailErr(t, "parse Cairo module", err)
		if syn.Malformed || !slices.ContainsFunc(syn.Nodes, func(n graph.Node) bool { return n.Kind == m.kind && m.text[n.Start:n.End] == m.target }) {
			t.Fatalf("missing module witness %s: %+v", m.target, syn)
		}
	}
}

func TestJSXAndUnsupportedTSXRouting(t *testing.T) {
	const code = "function f(){return 1} function View(){return <div>π{f()}</div>}"
	p := New()
	if filekind.LanguageForPath("app.tsx") != "" {
		t.Fatal("TSX needs a registered provider and independent grammar cases")
	}
	ctx, parses := countParses(t.Context())
	if _, err := p.Parse(ctx, graph.File{Path: "app.tsx", Lang: "typescript"}, []byte(code)); err == nil || parses.Load() != 0 {
		t.Fatal("accepted TSX as TypeScript")
	}
	for _, path := range []string{"app.jsx", "app.js"} {
		syn, err := p.Parse(t.Context(), graph.File{Path: path, Lang: "javascript"}, []byte(code))
		testutil.FailErr(t, "parse JSX", err)
		if syn.Malformed || !slices.ContainsFunc(syn.Nodes, func(n graph.Node) bool { return n.Kind == "call_expression" && code[n.Start:n.End] == "f()" }) {
			t.Fatalf("lost JSX expression or byte coordinates for %s: %+v", path, syn)
		}
	}
}

func TestFreshScopeCountsEachParseOnce(t *testing.T) {
	p := New()
	ctx, parses := countParses(t.Context())
	ctx = p.FreshScope(p.FreshScope(p.Scope(ctx)))
	_, err := p.Parse(ctx, graph.File{Path: "fresh.py", Lang: "python"}, []byte("a=1\n"))
	testutil.FailErr(t, "fresh projection", err)
	if parses.Load() != 1 {
		t.Fatalf("parses=%d", parses.Load())
	}
}

func TestPrepareParsersContinuesAfterFirstFileFailsGrammarLookup(t *testing.T) {
	p := New()
	var prepared []string
	err := p.prepareGrammars(t.Context(), []graph.File{
		{Path: "mismatched.txt", Lang: "python"},
		{Path: "valid.py", Lang: "python"},
	}, func(entry grammars.LangEntry) {
		prepared = append(prepared, entry.Name)
	})
	testutil.FailErr(t, "prepare grammars", err)
	if !slices.Equal(prepared, []string{"python"}) {
		t.Fatalf("prepared = %v, want [python]", prepared)
	}
}
