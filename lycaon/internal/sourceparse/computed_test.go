package sourceparse

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// A call whose callee is the value of another call is dynamic dispatch in
// every grammar that has the form, decided from the callee's syntax. The
// call producing the callee still resolves.
func TestComputedCalleesAreDynamicDispatch(t *testing.T) {
	registry := managed(t, workspace{"a.py": "def f():\n    return 1\n"})
	const callable = "SELECT lang,support FROM capabilities WHERE relation='unresolved_calls' AND support<>'inapplicable' ORDER BY lang"
	var langs []string
	for _, line := range strings.Split(strings.TrimSpace(registry.query(t, callable, 0)), "\n") {
		lang, _, _ := strings.Cut(line, "|")
		langs = append(langs, lang)
		_, none := grammar.NoComputed[lang]
		s, ok := grammar.Computed[lang]
		if none == ok {
			t.Errorf("callable grammar %s needs exactly one of a computed callee obligation or a reason it has none", lang)
			continue
		}
		if none {
			continue
		}
		t.Run(lang, func(t *testing.T) {
			files := workspace{s.Path: s.Text}
			requireWellFormed(t, files)
			at := strings.Index(s.Text, s.At)
			if at < 0 || !strings.HasSuffix(s.At, s.Site) {
				t.Fatal("invalid computed callee marker")
			}
			start := at + len(s.At) - len(s.Site)
			c := managed(t, files)
			// unresolved_calls is complete unless the grammar's model leaves
			// other parts of this file out.
			status := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
				status = 3
			}
			site := fmt.Sprintf("SELECT u.reason FROM unresolved_calls u JOIN nodes n ON n.id=u.site_id WHERE n.start_byte=%d AND n.end_byte=%d", start, start+len(s.Site))
			if got := strings.TrimSpace(c.query(t, site, status)); got != "dynamic_dispatch" {
				t.Fatalf("computed callee %q recorded as %q", s.Site, got)
			}
			// The computed site leaves calls incomplete.
			inner := "SELECT count(*) FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.name='f'"
			if got := strings.TrimSpace(c.query(t, inner, 3)); got == "0" {
				t.Fatal("the call producing the callee did not resolve to f")
			}
			if lang == "scheme" {
				if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE spelling='define'", status)); got != "0" {
					t.Fatalf("scheme define forms recorded %s times in unresolved_calls", got)
				}
			}
		})
	}
	for lang := range grammar.Computed {
		if !slices.Contains(langs, lang) {
			t.Errorf("computed callee obligation for %s, which has no callable model", lang)
		}
	}
	for lang := range grammar.NoComputed {
		if !slices.Contains(langs, lang) {
			t.Errorf("no computed callee reason for %s, which has no callable model", lang)
		}
	}
}

// A callee named with punctuation the grammar allows in names is a name:
// the call resolves to its declaration.
func TestPunctuatedCalleeNamesResolve(t *testing.T) {
	for lang, s := range grammar.Punctuated {
		t.Run(lang, func(t *testing.T) {
			files := workspace{s.Path: s.Text}
			requireWellFormed(t, files)
			c := managed(t, files)
			// The answer is complete unless the grammar's model leaves part
			// of either relation out.
			status := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation IN ('calls','definitions') AND complete=0", 0)) != "0" {
				status = 3
			}
			q := fmt.Sprintf("SELECT count(*) FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.name='%s'", s.Name)
			if got := strings.TrimSpace(c.query(t, q, status)); got != "1" {
				t.Fatalf("calls of %s resolved %s times", s.Name, got)
			}
			if lang == "scheme" {
				uStatus := 0
				if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
					uStatus = 3
				}
				if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE spelling='define'", uStatus)); got != "0" {
					t.Fatalf("scheme define forms recorded %s times in unresolved_calls", got)
				}
			}
		})
	}
}

// A list that standard Scheme syntax reads as a binding, formal or clause is
// not a call, even when a list heads it.
func TestSchemeSyntaxOperandsAreNotCalls(t *testing.T) {
	for form, text := range grammar.SchemeSyntax {
		t.Run(form, func(t *testing.T) {
			files := workspace{"a.scm": "(define (g x p)\n  " + text + ")\n"}
			requireWellFormed(t, files)
			c := managed(t, files)
			status := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
				status = 3
			}
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE reason='dynamic_dispatch'", status)); got != "0" {
				t.Fatalf("%s lists of %s recorded as computed calls", got, form)
			}
		})
	}
}

type expectedCallSite struct {
	marker string // unique substring ending with site
	site   string // exact call list text
	label  string // callee name (for calls) or reason (for unresolved_calls)
}

func assertExactCallSites(t *testing.T, c *command, src string, wantCalls, wantUnresolved []expectedCallSite) {
	t.Helper()
	resolveSpans := func(want []expectedCallSite) []string {
		var rows []string
		for _, w := range want {
			at := strings.Index(src, w.marker)
			if at < 0 || !strings.HasSuffix(w.marker, w.site) {
				t.Fatalf("marker %q (site %q) not found in %q", w.marker, w.site, src)
			}
			start := at + len(w.marker) - len(w.site)
			rows = append(rows, fmt.Sprintf("%s|%d|%d", w.label, start, start+len(w.site)))
		}
		slices.Sort(rows)
		return rows
	}
	queryRows := func(sql string, status int) []string {
		raw := strings.TrimSpace(c.query(t, sql, status))
		if raw == "" {
			return nil
		}
		rows := strings.Split(raw, "\n")
		slices.Sort(rows)
		return rows
	}

	callStatus := 0
	if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation IN ('calls','definitions') AND complete=0", 0)) != "0" {
		callStatus = 3
	}
	gotCalls := queryRows("SELECT d.name||'|'||n.start_byte||'|'||n.end_byte FROM calls c JOIN definitions d ON d.id=c.callee_id JOIN nodes n ON n.id=c.site_id", callStatus)
	if want := resolveSpans(wantCalls); !slices.Equal(gotCalls, want) {
		t.Fatalf("calls = %v, want %v", gotCalls, want)
	}

	uStatus := 0
	if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
		uStatus = 3
	}
	gotUnresolved := queryRows("SELECT u.reason||'|'||n.start_byte||'|'||n.end_byte FROM unresolved_calls u JOIN nodes n ON n.id=u.site_id", uStatus)
	if want := resolveSpans(wantUnresolved); !slices.Equal(gotUnresolved, want) {
		t.Fatalf("unresolved_calls = %v, want %v", gotUnresolved, want)
	}
}

// Scheme special forms (definitions, bindings, quotation) are never call sites;
// only executable calls in initializers, updates, unquoted positions and bodies
// count, each checked by exact site identity (byte span + callee/reason).
func TestSchemeSpecialFormsAndQuotationCallSites(t *testing.T) {
	const header = "(define (f) 1)\n(define (g) 2)\n"
	cases := []struct {
		name           string
		body           string
		wantCalls      []expectedCallSite
		wantUnresolved []expectedCallSite
	}{
		{
			name:      "definition-and-body",
			body:      "(define (caller) (f))\n",
			wantCalls: []expectedCallSite{{marker: "(caller) (f)", site: "(f)", label: "f"}},
		},
		{
			name:      "variable-initializer",
			body:      "(define v (f))\n",
			wantCalls: []expectedCallSite{{marker: "v (f)", site: "(f)", label: "f"}},
		},
		{
			name:      "define-values-binding-list",
			body:      "(define-values (x y) (f))\n",
			wantCalls: []expectedCallSite{{marker: "(x y) (f)", site: "(f)", label: "f"}},
		},
		{
			name: "do-bindings-initializers-updates",
			body: "(define (loop) (do ((x (f) (g)) (y (g))) ((f) (g)) (f)))\n",
			wantCalls: []expectedCallSite{
				{marker: "(x (f)", site: "(f)", label: "f"},
				{marker: "(x (f) (g)", site: "(g)", label: "g"},
				{marker: "(y (g)", site: "(g)", label: "g"},
				{marker: "((f)", site: "(f)", label: "f"},
				{marker: "((f) (g)", site: "(g)", label: "g"},
				{marker: "(g)) (f)", site: "(f)", label: "f"},
			},
		},
		{
			name: "let-values-nested-bindings",
			body: "(define (lv) (let-values (((x y) (f))) (let*-values (((a b) (g))) (f))))\n",
			wantCalls: []expectedCallSite{
				{marker: "(x y) (f)", site: "(f)", label: "f"},
				{marker: "(a b) (g)", site: "(g)", label: "g"},
				{marker: "))) (f)", site: "(f)", label: "f"},
			},
		},
		{
			name: "formals-and-curried-define",
			body: "(define (h a b) (f))\n(define (((curried a) b) c) (g))\n",
			wantCalls: []expectedCallSite{
				{marker: "(h a b) (f)", site: "(f)", label: "f"},
				{marker: "c) (g)", site: "(g)", label: "g"},
			},
		},
		{
			name: "case-and-case-lambda",
			body: "(define cl (case-lambda ((a b) (f))))\n(define (cs v) (case v ((x y) (g))))\n",
			wantCalls: []expectedCallSite{
				{marker: "(a b) (f)", site: "(f)", label: "f"},
				{marker: "(x y) (g)", site: "(g)", label: "g"},
			},
		},
		{
			name: "define-syntax-not-a-call",
			body: "(define-syntax m (syntax-rules () ((_ x) x)))\n",
		},
		{
			name: "quoted-data-not-a-call",
			body: "(define (q) '(f) '((f)) (quote (f)) '(a ,(f)))\n",
		},
		{
			name: "quasiquote-and-nested-unquote",
			body: "(define (qq) `(f) `(a ,(f)) `(a ,@(g)) `(a `,(f)) ``(a ,(f) ,,(g)) (quasiquote (a (unquote (f)))))\n",
			wantCalls: []expectedCallSite{
				{marker: "`(a ,(f)", site: "(f)", label: "f"},
				{marker: ",@(g)", site: "(g)", label: "g"},
				{marker: ",,(g)", site: "(g)", label: "g"},
				{marker: "(unquote (f)", site: "(f)", label: "f"},
			},
		},
		{
			name: "let-and-letrec-initializers-and-bodies",
			body: "(define (b) (let ((x (f))) (let* ((y (g))) (letrec ((k (lambda () (f)))) (k)))))\n",
			wantCalls: []expectedCallSite{
				{marker: "(x (f)", site: "(f)", label: "f"},
				{marker: "(y (g)", site: "(g)", label: "g"},
				{marker: "() (f)", site: "(f)", label: "f"},
				{marker: ")) (k)", site: "(k)", label: "k"},
			},
		},
		{
			name:      "dynamic-and-higher-order-forms",
			body:      "(define (d fn) (fn) ((f)))\n",
			wantCalls: []expectedCallSite{{marker: "((f)", site: "(f)", label: "f"}},
			wantUnresolved: []expectedCallSite{
				{marker: "fn) (fn)", site: "(fn)", label: "unresolved_target"},
				{marker: "(fn) ((f))", site: "((f))", label: "dynamic_dispatch"},
			},
		},
	}

	specials := map[string]bool{}
	for _, form := range strings.Fields(graph.SpecialForms["scheme"]) {
		specials[form] = true
	}
	if len(specials) == 0 {
		t.Fatal("graph.SpecialForms[scheme] returned no forms")
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := header + tc.body
			files := workspace{"a.scm": src}
			requireWellFormed(t, files)
			c := managed(t, files)
			assertExactCallSites(t, c, src, tc.wantCalls, tc.wantUnresolved)
			uStatus := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
				uStatus = 3
			}
			for _, sp := range strings.Split(strings.TrimSpace(c.query(t, "SELECT spelling FROM unresolved_calls", uStatus)), "\n") {
				if specials[sp] {
					t.Fatalf("registered scheme special form %q recorded in unresolved_calls", sp)
				}
			}
		})
	}
}

// Clojure syntax-quote tracks quotation depth across unquote and
// unquote-splicing, including nested syntax-quote, while keeping ordinary
// quoted data inert.
func TestClojureQuotationDepthPreservesUnquotedCalls(t *testing.T) {
	const src = "(ns a)\n(defn f [] 1)\n(defn g [] 2)\n(defn h [] `[~(f) ((f) x)] ``[~(f) ~~(g)] '~(f))\n"
	files := workspace{"a.clj": src}
	requireWellFormed(t, files)
	c := managed(t, files)

	callStatus := 0
	if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation IN ('calls','definitions') AND complete=0", 0)) != "0" {
		callStatus = 3
	}
	rawCalls := strings.TrimSpace(c.query(t, "SELECT d.name||'|'||n.start_byte||'|'||n.end_byte FROM calls c JOIN definitions d ON d.id=c.callee_id JOIN nodes n ON n.id=c.site_id ORDER BY n.start_byte", callStatus))
	var gotCalls []string
	if rawCalls != "" {
		gotCalls = strings.Split(rawCalls, "\n")
	}
	wantFStart := strings.Index(src, "`[~(f)") + len("`[~")
	wantGStart := strings.Index(src, "~~(g)") + len("~~")
	wantCalls := []string{
		fmt.Sprintf("f|%d|%d", wantFStart, wantFStart+len("(f)")),
		fmt.Sprintf("g|%d|%d", wantGStart, wantGStart+len("(g)")),
	}
	if !slices.Equal(gotCalls, wantCalls) {
		t.Fatalf("clojure calls = %v, want %v", gotCalls, wantCalls)
	}
	uStatus := 0
	if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
		uStatus = 3
	}
	if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls", uStatus)); got != "0" {
		t.Fatalf("clojure unresolved_calls = %s, want 0", got)
	}
}

// A complete caller query over a Scheme file with define forms stays complete:
// no false define call site makes it partial.
func TestSchemeDefineFileCallerQueryIsComplete(t *testing.T) {
	files := workspace{"a.scm": "(define (f) 1)\n(define (g) (f))\n"}
	requireWellFormed(t, files)
	c := managed(t, files)
	if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.name='f'", 0)); got != "1" {
		t.Fatalf("complete caller count = %s, want 1", got)
	}
	if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls", 0)); got != "0" {
		t.Fatalf("unresolved_calls = %s, want 0", got)
	}
}
