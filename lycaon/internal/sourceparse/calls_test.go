package sourceparse

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// callSource is one file with calls.
type callSource struct{ name, path, text string }

func callSources(t *testing.T) map[string][]callSource {
	t.Helper()
	out := map[string][]callSource{}
	for _, s := range grammar.Samples {
		out[s.Lang] = append(out[s.Lang], callSource{"sample", s.Path, s.Text})
		if text := grammar.Calls[s.Lang]; text != "" {
			out[s.Lang] = append(out[s.Lang], callSource{"calls", s.Path, text})
		}
		data, err := os.ReadFile(filepath.Join("..", "..", "test", "testdata", "opengrep", s.Lang+".yaml"))
		if os.IsNotExist(err) {
			continue
		}
		testutil.FailErr(t, "read scan corpus", err)
		var corpus struct {
			Cases []struct{ Name, File, Source string }
		}
		testutil.FailErr(t, "parse scan corpus", yaml.Unmarshal(data, &corpus))
		for _, c := range corpus.Cases {
			if filekind.LanguageForPath(c.File) == s.Lang {
				out[s.Lang] = append(out[s.Lang], callSource{c.Name, c.File, c.Source})
			}
		}
	}
	return out
}

// graphCall is a call site of the graph. Its name is empty when the callee is
// computed.
type graphCall struct {
	start, end int64
	name       string
}

func graphCalls(t *testing.T, s callSource) (sites []graphCall) {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	source := graph.NewSourceWithBudget(cache, workspace{s.path: s.text}, New(), nil)
	defer func() { testutil.FailErr(t, "close source", source.Close()) }()
	snap, err := source.Load(t.Context(), []string{"calls", "unresolved_calls", "nodes"})
	testutil.FailErr(t, "load calls", err)
	spans := map[string][2]int64{}
	cols := schemaCols(t, "nodes")
	for _, row := range snap.Tables["nodes"] {
		spans[reqString(t, row, cols, "id")] = [2]int64{reqInt64(t, row, cols, "start_byte"), reqInt64(t, row, cols, "end_byte")}
	}
	add := func(id, name string) {
		span := spans[id]
		sites = append(sites, graphCall{span[0], span[1], name})
	}
	cols = schemaCols(t, "calls")
	for _, row := range snap.Tables["calls"] {
		add(reqString(t, row, cols, "site_id"), reqString(t, row, cols, "callee"))
	}
	cols = schemaCols(t, "unresolved_calls")
	for _, row := range snap.Tables["unresolved_calls"] {
		name := optString(t, row, cols, "spelling")
		if reqString(t, row, cols, "reason") == string(relation.ReasonDynamicDispatch) {
			name = ""
		}
		add(reqString(t, row, cols, "site_id"), name)
	}
	return sites
}

var lastName = regexp.MustCompile(`[\w-]*$`)

// callNames lists what is called, without what qualifies it.
func callNames(sites []graphCall) (names []string) {
	for _, site := range sites {
		names = append(names, lastName.FindString(site.name))
	}
	return names
}

// In testdata/calls.txt every name that starts with call is called and every
// name that starts with decl is only declared.
func TestEveryCallOfALanguageIsReported(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/calls.txt")
	testutil.FailErr(t, "read cases", err)
	name := regexp.MustCompile(`\b(?:[Cc]all|[Dd]ecl)[A-Z_-][\w-]*`)
	covered := map[string]bool{}
	for _, fixture := range strings.Split("\n"+string(raw), "\n### ")[1:] {
		head, src, _ := strings.Cut(fixture, "\n")
		lang, file, _ := strings.Cut(head, " ")
		covered[lang] = true
		t.Run(lang, func(t *testing.T) {
			t.Parallel()
			called := callNames(graphCalls(t, callSource{lang, file, src}))
			for _, want := range name.FindAllString(src, -1) {
				if got := slices.Contains(called, want); got != strings.EqualFold(want[:4], "call") {
					t.Errorf("%s is called: %v", want, got)
				}
			}
		})
	}
	for lang := range grammar.Calls {
		if !covered[lang] {
			t.Errorf("%s has no case", lang)
		}
	}
}

// A call counts as long as nothing on the way from its name up to it is broken,
// whatever stands around it.
func TestBrokenFileKeepsCallsWithAWholeCallee(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		path, source string
		counts       bool
	}{
		"whole":                         {"a.js", "a.run(1);\n", true},
		"error in the arguments":        {"a.rs", "fn f() { a.run(1, = ); }\n", true},
		"error beside the call":         {"a.js", "a.run(1);\nlet = = ;\n", true},
		"error before the arguments":    {"a.js", "a.run = = (1);\n", false},
		"missing name":                  {"a.go", "package p\n\nfunc f() { a.(1) }\n", false},
		"unfinished call":               {"a.py", "x = = run(\n", false},
		"call inside an error":          {"a.js", "function f() {\n  run();\n\nfunction g() { return 1; }\n", true},
		"error between name and call":   {"a.rs", "fn f() { g() ) ] = } .run(1); }\n", false},
		"error in the receiver of Rust": {"a.rs", "fn f() { g(1, = ).run(1); }\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			calls := callNames(graphCalls(t, callSource{name, tc.path, tc.source}))
			if got := slices.Contains(calls, "run"); got != tc.counts {
				t.Errorf("counts %v, want %v: %q", got, tc.counts, calls)
			}
		})
	}
}

// A form that declares something reads its names, slots and parameters. Only
// the expressions inside them run, and here those all call run.
func TestDeclaringFormsCallOnlyTheirExpressions(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		"(defclass c (b) ((s :initform (run 1)) (u :type list)) (:documentation \"d\"))",
		"(define-condition c (b) ((s :initform (run 1))) (:report \"d\"))",
		"(defstruct (p (:include q)) (s (run 1)) u)",
		"(deftype d (&optional (n 1)) (run n))",
		"(define-modify-macro m (&optional (n (run 1))) +)",
	} {
		if got := callNames(graphCalls(t, callSource{"form", "a.lisp", text + "\n"})); !slices.Equal(got, []string{"run"}) {
			t.Errorf("%s calls %q", text, got)
		}
	}
}

// quotation is a Lisp operator around a form. apply moves from one template
// level to the next; data never runs.
type quotation struct {
	wrap  string
	apply func(level int, data bool) (int, bool)
}

func TestQuotedListsAreCallsOnlyWhereTheyRun(t *testing.T) {
	t.Parallel()
	quote := func(wrap string) quotation {
		return quotation{wrap, func(level int, data bool) (int, bool) { return level, data || level == 0 }}
	}
	template := func(wrap string) quotation {
		return quotation{wrap, func(level int, data bool) (int, bool) { return level + 1, data }}
	}
	unquote := func(wrap string) quotation {
		return quotation{wrap, func(level int, data bool) (int, bool) { return level - 1, data }}
	}
	for _, language := range []struct {
		path, define string
		operators    []quotation
	}{
		{"q.scm", "(define (m a)\n%s)\n", []quotation{
			quote("'(q %s)"), template("`(q %s)"), unquote(",%s"),
			quote("(quote (q %s))"), template("(quasiquote (q %s))"), unquote("(unquote %s)"),
		}},
		{"q.clj", "(defn m [a]\n%s)\n", []quotation{quote("'(q %s)"), template("`(q %s)"), unquote("~%s"), quote("(quote (q %s))")}},
		{"q.lisp", "(defun m (a)\n%s)\n", []quotation{quote("'(q %s)"), template("`(q %s)"), unquote(",%s"), quote("(quote (q %s))")}},
	} {
		var try func(form string, level int, data bool, depth int)
		try = func(form string, level int, data bool, depth int) {
			text := fmt.Sprintf(form, "(target 1)")
			calls := callNames(graphCalls(t, callSource{"quoted", language.path, fmt.Sprintf(language.define, text)}))
			if got, want := slices.Contains(calls, "target"), !data && level == 0; got != want {
				t.Errorf("%s: target in %s is a call: %v, runs: %v", language.path, text, got, want)
			}
			for _, op := range language.operators {
				// An unquote outside a template is an error.
				if next, inert := op.apply(level, data); next >= 0 && depth > 0 {
					try(fmt.Sprintf(form, op.wrap), next, inert, depth-1)
				}
			}
		}
		try("%s", 0, false, 3)
	}
}
