package repomap

import (
	"context"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter/grammars"
)

// A list is a call exactly when evaluating the text would run it. Quoting nests,
// so every order of the operators up to three deep is tried in each language
// that has them.
func TestQuotedListsAreCallsOnlyWhereTheyRun(t *testing.T) {
	type operator struct {
		name string
		wrap string
		// apply moves from one level to the next; data is final.
		apply func(level int, data bool) (int, bool)
	}
	quote := func(level int, data bool) (int, bool) { return level, data || level == 0 }
	quasi := func(level int, data bool) (int, bool) { return level + 1, data }
	unquote := func(level int, data bool) (int, bool) { return max(level-1, 0), data }
	for _, language := range []struct {
		file, define string
		operators    []operator
	}{
		{"q.scm", "(define (m a)\n%s)\n", []operator{
			{"quote", "'(q %s)", quote}, {"quasiquote", "`(q %s)", quasi}, {"unquote", ",%s", unquote},
			{"quote form", "(quote (q %s))", quote}, {"quasiquote form", "(quasiquote (q %s))", quasi}, {"unquote form", "(unquote %s)", unquote},
		}},
		{"q.clj", "(defn m [a]\n%s)\n", []operator{
			{"quote", "'(q %s)", quote}, {"syntax quote", "`(q %s)", quasi}, {"unquote", "~%s", unquote}, {"quote form", "(quote (q %s))", quote},
		}},
		{"q.lisp", "(defun m (a)\n%s)\n", []operator{
			{"quote", "'(q %s)", quote}, {"backquote", "`(q %s)", quasi}, {"comma", ",%s", unquote}, {"quote form", "(quote (q %s))", quote},
		}},
	} {
		var try func(chain []operator)
		try = func(chain []operator) {
			level, data, opened := 0, false, 0
			var names []string
			text := "(target 1)"
			for _, op := range chain {
				names = append(names, op.name)
				if strings.HasPrefix(op.name, "unquote") || op.name == "comma" {
					if opened == 0 {
						return // an unquote outside a template is an error
					}
					opened--
				} else if !strings.HasPrefix(op.name, "quote") {
					opened++
				}
				level, data = op.apply(level, data)
			}
			for _, op := range slices.Backward(chain) {
				text = fmt.Sprintf(op.wrap, text)
			}
			src := fmt.Sprintf(language.define, text)
			out := TagsFromBytes(t.Context(), language.file, []byte(src))
			if out.Failure != nil {
				t.Fatalf("%s %v: %v", language.file, names, out.Failure)
			}
			got := slices.ContainsFunc(out.Calls, func(c CallReference) bool { return c.Name == "target" })
			if want := !data && level == 0; got != want {
				t.Errorf("%s: target in %s counted as a call: %v, runs: %v", language.file, text, got, want)
			}
			if len(chain) < 3 {
				for _, op := range language.operators {
					try(append(slices.Clone(chain), op))
				}
			}
		}
		try(nil)
	}
}

// A tag query reports every kind of declaration its language has, once, and
// every form of call. In the cases a declared name starts with decl and a called
// one with call.
func TestEveryDeclarationAndCallOfALanguageIsReported(t *testing.T) {
	raw, err := os.ReadFile("testdata/declarations.txt")
	testutil.FailErr(t, "read cases", err)
	declared := regexp.MustCompile(`\b(?:[Dd]ecl|DECL)[A-Z_-][\w-]*`)
	called := regexp.MustCompile(`\b[Cc]all[A-Z_-][\w-]*`)
	covered := make(map[string]bool)
	for _, fixture := range strings.Split("\n"+string(raw), "\n### ")[1:] {
		head, src, _ := strings.Cut(fixture, "\n")
		grammar, file, _ := strings.Cut(head, " ")
		covered[grammar] = true
		t.Run(grammar, func(t *testing.T) {
			out := TagsFromBytes(t.Context(), file, []byte(src))
			if out.Failure != nil {
				t.Fatalf("parse: %v", out.Failure)
			}
			defined := make(map[string]bool)
			spans := make(map[string]bool)
			for _, d := range out.Definitions {
				defined[d.Name] = true
				span := fmt.Sprint(d.StartByte, d.EndByte, d.Name)
				if spans[span] {
					t.Errorf("%s is reported twice for one declaration", d.Name)
				}
				spans[span] = true
			}
			for _, name := range declared.FindAllString(src, -1) {
				if !defined[name] {
					t.Errorf("declaration %s is not reported", name)
				}
			}
			calls := make(map[string]bool)
			for _, c := range out.Calls {
				calls[c.Name] = true
			}
			for _, name := range called.FindAllString(src, -1) {
				if !calls[name] {
					t.Errorf("call of %s is not reported", name)
				}
				if defined[name] {
					t.Errorf("called name %s is reported as a declaration", name)
				}
			}
		})
	}
	for _, grammar := range filekind.SupportedLanguages() {
		if !covered[grammar] {
			t.Errorf("%s has no case", grammar)
		}
	}
}

// Callables of one name are told apart by every scope their grammar declares: a
// change in one is reported for it and for what holds it, and for nothing else.
func TestSameNamedCallablesAreToldApartInEveryDeclaredScope(t *testing.T) {
	raw, err := os.ReadFile("testdata/same-named-callables.txt")
	testutil.FailErr(t, "read cases", err)
	covered := make(map[string][]string)
	for _, fixture := range strings.Split(string(raw), "\n### ")[1:] {
		head, src, _ := strings.Cut(fixture, "\n")
		var grammar, scope, file string
		_, err := fmt.Sscan(head, &grammar, &scope, &file)
		testutil.FailErr(t, "read case "+head, err)
		covered[grammar] = append(covered[grammar], scope)
		t.Run(grammar+"/"+scope+"/"+file, func(t *testing.T) {
			before := TagsFromBytes(t.Context(), file, []byte(src))
			after := TagsFromBytes(t.Context(), file, []byte(strings.Replace(src, "two", "three", 1)))
			if before.Failure != nil || after.Failure != nil {
				t.Fatalf("parse: %v, %v", before.Failure, after.Failure)
			}
			edit := strings.Index(src, "two")
			want := make(map[string]bool)
			same := 0
			for _, c := range before.Callables {
				if c.StartByte <= edit && edit < c.EndByte {
					want[c.Scope+"/"+c.Name] = true
				}
				if strings.EqualFold(c.Name, "run") {
					same++
				}
			}
			changed := DiffCallables(before.Language, before.Callables, after.Callables)
			for _, c := range changed {
				if !want[c.Scope+"/"+c.Name] || c.Kind != CallableBodyChanged {
					t.Errorf("changed = %+v, want only %v", c, want)
				}
			}
			if before.Language != grammar || same != 2 || len(want) == 0 || len(changed) != len(want) {
				t.Fatalf("%s: %d changes, want %v; callables = %+v", before.Language, len(changed), want, before.Callables)
			}
		})
	}
	for _, grammar := range filekind.SupportedLanguages() {
		facts := filekind.CallableFacts(grammar)
		if facts == nil {
			continue
		}
		declared := slices.Collect(maps.Keys(facts.Scopes))
		for scope := range facts.Sections {
			declared = append(declared, scope+";")
		}
		if len(facts.OwnScope) > 0 || facts.QualifiedName.At != "" {
			declared = append(declared, "own")
		}
		slices.Sort(declared)
		got := covered[grammar]
		slices.Sort(got)
		if got = slices.Compact(got); !slices.Equal(got, declared) {
			t.Errorf("%s: cases for %v, scopes declared %v", grammar, got, declared)
		}
	}
}

// Every field and node kind the catalog names exists in its grammar.
func TestCatalogNamesExistInTheirGrammars(t *testing.T) {
	for _, grammar := range filekind.SupportedLanguages() {
		lang := grammars.DetectLanguageByName(grammar).Language()
		known := func(name string) bool {
			return slices.Contains(lang.SymbolNames, name) || slices.Contains(lang.FieldNames, name)
		}
		names := slices.Clone(filekind.CommentKinds(grammar))
		if facts := filekind.CallableFacts(grammar); facts != nil {
			names = append(names, facts.Wraps...)
			names = append(names, facts.Prefixes...)
			names = append(names, facts.QualifiedName.Are...)
			paths := slices.Concat(facts.Body, facts.OwnScope, []string{facts.ScopeHeads.At, facts.QualifiedName.At})
			for kind, naming := range facts.Scopes {
				names = append(names, kind)
				paths = append(paths, naming...)
			}
			for _, body := range facts.Sections {
				paths = append(paths, body)
			}
			for kind, binding := range facts.Bindings {
				names = append(append(append(names, kind), binding.Callables...), binding.Statement...)
				paths = append(paths, binding.Name, binding.Value)
			}
			for _, path := range paths {
				names = append(names, filekind.GrammarPathNames(path)...)
			}
		}
		for _, name := range names {
			if !known(name) {
				t.Errorf("%s has no field or node kind %q", grammar, name)
			}
		}
	}
}

// A page with more units than are kept still has every script's calls and
// callables, and says that its units are cut.
func TestScriptsAfterTheLastKeptUnitStillCount(t *testing.T) {
	script := "<script>\nfunction late() {\n  helper();\n}\n</script>\n"
	for file, page := range map[string]string{
		"a.html": "%s" + script,
		"a.vue":  "<template>\n%s</template>\n" + script,
	} {
		for _, blocks := range []int{1, maxStructuralUnits + 1} {
			out := TagsFromBytes(t.Context(), file, fmt.Appendf(nil, page, strings.Repeat("<p>\nx\n</p>\n", blocks)))
			if out.Failure != nil || out.EmbeddedFailure != nil {
				t.Fatalf("%s: parse: %v, %v", file, out.Failure, out.EmbeddedFailure)
			}
			if len(out.Calls) != 1 || len(out.Callables) != 1 || out.UnitsTruncated != (blocks > maxStructuralUnits) {
				t.Errorf("%s with %d blocks: calls %v, callables %v, cut %v", file, blocks, out.Calls, out.Callables, out.UnitsTruncated)
			}
		}
	}
}

// A page whose script could not be analyzed keeps its own facts and says that
// the script's are missing.
func TestUnreadScriptIsReported(t *testing.T) {
	src := []byte("<h1>Title</h1>\n<script>\nfunction a() { b(); }\n</script>\n")
	entry := grammars.DetectLanguageByName("html")
	tree, err := tsparse.Parse(t.Context(), entry.Language(), src, tsparse.Analysis)
	testutil.FailErr(t, "parse page", err)
	defer tree.Release()
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for _, script := range []struct {
		ctx  context.Context
		read bool
	}{{t.Context(), true}, {ended, false}} {
		units, truncated, embedded := extractStructuralUnits(script.ctx, "html", entry.Language(), tree, src, nil)
		if len(units) == 0 {
			t.Fatal("the page lost its own units")
		}
		if (embedded.failure == nil) != script.read || truncated == script.read || (len(embedded.calls) > 0) != script.read {
			t.Fatalf("script read %v: failure %v, truncated %v, calls %v", script.read, embedded.failure, truncated, embedded.calls)
		}
	}
}
