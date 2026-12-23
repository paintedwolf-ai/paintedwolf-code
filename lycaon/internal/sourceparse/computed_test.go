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
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE reason='dynamic_dispatch'", status)); got != "1" {
				t.Fatalf("computed callee %q recorded %s dynamic_dispatch sites, want 1", s.Site, got)
			}
			// The computed site leaves calls incomplete.
			inner := "SELECT count(*) FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.name='f'"
			if got := strings.TrimSpace(c.query(t, inner, 3)); got != "1" {
				t.Fatalf("the call producing the callee resolved to f %s times, want 1", got)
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

// A computed head and every real call nested inside its head or arguments each
// count exactly once.
func TestComputedHeadAndNestedCallsCountOnce(t *testing.T) {
	for lang, s := range grammar.ComputedNested {
		t.Run(lang, func(t *testing.T) {
			files := workspace{s.Path: s.Text}
			requireWellFormed(t, files)
			c := managed(t, files)
			status := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
				status = 3
			}
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE reason='dynamic_dispatch'", status)); got != "1" {
				t.Fatalf("computed head recorded %s dynamic_dispatch sites, want 1", got)
			}
			for _, name := range s.Calls {
				q := fmt.Sprintf("SELECT count(*) FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.name='%s'", name)
				if got := strings.TrimSpace(c.query(t, q, 3)); got != "1" {
					t.Fatalf("nested call %q resolved %s times, want 1", name, got)
				}
			}
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM calls", 3)); got != fmt.Sprintf("%d", len(s.Calls)) {
				t.Fatalf("total resolved calls = %s, want %d", got, len(s.Calls))
			}
		})
	}
}

// Quoted data shaped like a computed-head call (such as '((f) x)) must record
// neither a computed call site nor any nested call site.
func TestQuotedComputedHeadsRecordNoSite(t *testing.T) {
	for name, s := range grammar.QuotedComputed {
		t.Run(name, func(t *testing.T) {
			files := workspace{s.Path: s.Text}
			requireWellFormed(t, files)
			start := strings.Index(s.Text, s.Quote)
			if start < 0 {
				t.Fatalf("quote marker %q not found in fixture", s.Quote)
			}
			end := start + len(s.Quote)
			c := managed(t, files)
			callStatus := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='calls' AND complete=0", 0)) != "0" {
				callStatus = 3
			}
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM calls", callStatus)); got != "0" {
				t.Fatalf("quoted data %q recorded %s resolved calls, want 0", s.Quote, got)
			}
			unresolvedStatus := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
				unresolvedStatus = 3
			}
			q := fmt.Sprintf("SELECT count(*) FROM unresolved_calls u JOIN nodes n ON n.id=u.site_id WHERE n.start_byte>=%d AND n.end_byte<=%d", start, end)
			if got := strings.TrimSpace(c.query(t, q, unresolvedStatus)); got != "0" {
				t.Fatalf("quoted data %q recorded %s unresolved call sites inside quote, want 0", s.Quote, got)
			}
		})
	}
}

// Quasiquotation and syntax-quotation track nesting depth across unquote and
// unquote-splicing forms: expressions back at depth 0 record their calls, while
// quoted data at depth > 0 and ordinary quotes at depth 0 stay inert.
func TestQuotationDepthPreservesUnquotedCalls(t *testing.T) {
	for name, s := range grammar.QuotationDepth {
		t.Run(name, func(t *testing.T) {
			files := workspace{s.Path: s.Text}
			requireWellFormed(t, files)
			c := managed(t, files)
			callStatus := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='calls' AND complete=0", 0)) != "0" {
				callStatus = 3
			}
			for fn, want := range s.ExpectedCalls {
				q := fmt.Sprintf("SELECT count(*) FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.name='%s'", fn)
				if got := strings.TrimSpace(c.query(t, q, callStatus)); got != fmt.Sprintf("%d", want) {
					t.Fatalf("call to %q resolved %s times, want %d", fn, got, want)
				}
			}
			unresolvedStatus := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
				unresolvedStatus = 3
			}
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE reason='dynamic_dispatch'", unresolvedStatus)); got != fmt.Sprintf("%d", s.DynamicDispatch) {
				t.Fatalf("dynamic_dispatch sites = %s, want %d", got, s.DynamicDispatch)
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

type schemeFormObligation struct {
	role           string
	body           string
	wantCalls      []expectedCallSite
	wantUnresolved []expectedCallSite
}

// schemeFormObligations pairs every registered Scheme special form in
// graph.SpecialForms("scheme") with its explicit operand role and exact
// call-site expectations.
var schemeFormObligations = map[string]schemeFormObligation{
	"define": {
		role: "binding-and-curried-formals",
		body: "(define (h a b) (f))\n(define v (g))\n(define (((curried a) b) c) (f))\n",
		wantCalls: []expectedCallSite{
			{marker: "(h a b) (f)", site: "(f)", label: "f"},
			{marker: "v (g)", site: "(g)", label: "g"},
			{marker: "c) (f)", site: "(f)", label: "f"},
		},
	},
	"define-syntax": {
		role: "syntax-definition",
		body: "(define-syntax m (syntax-rules () ((_ x) x)))\n",
	},
	"define-values": {
		role:      "binding-list-and-initializer",
		body:      "(define-values (x y) (f))\n",
		wantCalls: []expectedCallSite{{marker: "(x y) (f)", site: "(f)", label: "f"}},
	},
	"define-record-type": {
		role: "record-syntax",
		body: "(define-record-type <pare> (kons x y) pare? (x kar set-kar!) (y kdr))\n",
	},
	"define-library": {
		role:      "library-name-and-body",
		body:      "(define-library (b) (export f) (import (scheme base)) (begin (f)))\n",
		wantCalls: []expectedCallSite{{marker: "(begin (f)", site: "(f)", label: "f"}},
	},
	"lambda": {
		role:      "formals-and-body",
		body:      "(define fn (lambda (x y) (f)))\n",
		wantCalls: []expectedCallSite{{marker: "(x y) (f)", site: "(f)", label: "f"}},
	},
	"case-lambda": {
		role: "clause-head-formals-and-body",
		body: "(define cl (case-lambda ((a b) (f)) ((x) (g))))\n",
		wantCalls: []expectedCallSite{
			{marker: "(a b) (f)", site: "(f)", label: "f"},
			{marker: "(x) (g)", site: "(g)", label: "g"},
		},
	},
	"let": {
		role: "binding-entries-and-body",
		body: "(define (b) (let ((x (f))) (let loop ((y (g))) (f))))\n",
		wantCalls: []expectedCallSite{
			{marker: "(x (f)", site: "(f)", label: "f"},
			{marker: "(y (g)", site: "(g)", label: "g"},
			{marker: ")) (f)", site: "(f)", label: "f"},
		},
	},
	"let*": {
		role: "binding-entries-and-body",
		body: "(define (b) (let* ((x (f)) (y (g))) (f)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(x (f)", site: "(f)", label: "f"},
			{marker: "(y (g)", site: "(g)", label: "g"},
			{marker: ")) (f)", site: "(f)", label: "f"},
		},
	},
	"letrec": {
		role: "binding-entries-and-body",
		body: "(define (b) (letrec ((k (lambda () (f)))) (k)))\n",
		wantCalls: []expectedCallSite{
			{marker: "() (f)", site: "(f)", label: "f"},
			{marker: ")) (k)", site: "(k)", label: "k"},
		},
	},
	"letrec*": {
		role: "binding-entries-and-body",
		body: "(define (b) (letrec* ((x (f)) (y (g))) (f)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(x (f)", site: "(f)", label: "f"},
			{marker: "(y (g)", site: "(g)", label: "g"},
			{marker: ")) (f)", site: "(f)", label: "f"},
		},
	},
	"let-values": {
		role: "nested-binding-heads-and-body",
		body: "(define (b) (let-values (((x y) (f))) (g)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(x y) (f)", site: "(f)", label: "f"},
			{marker: "))) (g)", site: "(g)", label: "g"},
		},
	},
	"let*-values": {
		role: "nested-binding-heads-and-body",
		body: "(define (b) (let*-values (((a b) (g))) (f)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(a b) (g)", site: "(g)", label: "g"},
			{marker: "))) (f)", site: "(f)", label: "f"},
		},
	},
	"let-syntax": {
		role:      "syntax-bindings-and-body",
		body:      "(define (b) (let-syntax ((m (syntax-rules () ((_ x) x)))) (f)))\n",
		wantCalls: []expectedCallSite{{marker: ")))) (f)", site: "(f)", label: "f"}},
	},
	"letrec-syntax": {
		role:      "syntax-bindings-and-body",
		body:      "(define (b) (letrec-syntax ((m (syntax-rules () ((_ x) x)))) (g)))\n",
		wantCalls: []expectedCallSite{{marker: ")))) (g)", site: "(g)", label: "g"}},
	},
	"parameterize": {
		role: "binding-entries-and-body",
		body: "(define (b) (parameterize ((p (f))) (g)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(p (f)", site: "(f)", label: "f"},
			{marker: ")) (g)", site: "(g)", label: "g"},
		},
	},
	"guard": {
		role: "clause-entries-and-body",
		body: "(define (b) (guard (ex ((f) (g))) (f)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(ex ((f)", site: "(f)", label: "f"},
			{marker: "((f) (g)", site: "(g)", label: "g"},
			{marker: "))) (f)", site: "(f)", label: "f"},
		},
	},
	"do": {
		role: "binding-entries-initializers-updates",
		body: "(define (b) (do ((x (f) (g)) (y (g))) ((f) (g)) (f)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(x (f)", site: "(f)", label: "f"},
			{marker: "(x (f) (g)", site: "(g)", label: "g"},
			{marker: "(y (g)", site: "(g)", label: "g"},
			{marker: "((f)", site: "(f)", label: "f"},
			{marker: "((f) (g)", site: "(g)", label: "g"},
			{marker: "(g)) (f)", site: "(f)", label: "f"},
		},
	},
	"cond": {
		role: "clauses-executable",
		body: "(define (b) (cond ((f) (g)) (else (f))))\n",
		wantCalls: []expectedCallSite{
			{marker: "((f)", site: "(f)", label: "f"},
			{marker: "((f) (g)", site: "(g)", label: "g"},
			{marker: "(else (f)", site: "(f)", label: "f"},
		},
	},
	"case": {
		role: "clause-head-nested-data-and-body",
		body: "(define (b v) (case v (((f x)) (g)) ((a b) (f))))\n",
		wantCalls: []expectedCallSite{
			{marker: "((f x)) (g)", site: "(g)", label: "g"},
			{marker: "(a b) (f)", site: "(f)", label: "f"},
		},
	},
	"if": {
		role: "no-syntax-operands",
		body: "(define (b) (if (f) (g) (f)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(if (f)", site: "(f)", label: "f"},
			{marker: "(if (f) (g)", site: "(g)", label: "g"},
			{marker: "(g) (f)", site: "(f)", label: "f"},
		},
	},
	"when": {
		role: "no-syntax-operands",
		body: "(define (b) (when (f) (g)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(when (f)", site: "(f)", label: "f"},
			{marker: "(f) (g)", site: "(g)", label: "g"},
		},
	},
	"unless": {
		role: "no-syntax-operands",
		body: "(define (b) (unless (f) (g)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(unless (f)", site: "(f)", label: "f"},
			{marker: "(f) (g)", site: "(g)", label: "g"},
		},
	},
	"begin": {
		role: "no-syntax-operands",
		body: "(define (b) (begin (f) (g)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(begin (f)", site: "(f)", label: "f"},
			{marker: "(f) (g)", site: "(g)", label: "g"},
		},
	},
	"and": {
		role: "no-syntax-operands",
		body: "(define (b) (and (f) (g)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(and (f)", site: "(f)", label: "f"},
			{marker: "(f) (g)", site: "(g)", label: "g"},
		},
	},
	"or": {
		role: "no-syntax-operands",
		body: "(define (b) (or (f) (g)))\n",
		wantCalls: []expectedCallSite{
			{marker: "(or (f)", site: "(f)", label: "f"},
			{marker: "(f) (g)", site: "(g)", label: "g"},
		},
	},
	"set!": {
		role:      "no-syntax-operands",
		body:      "(define x 0)\n(define (b) (set! x (f)))\n",
		wantCalls: []expectedCallSite{{marker: "x (f)", site: "(f)", label: "f"}},
	},
	"quote": {
		role: "quotation",
		body: "(define (b) '(f) '((f)) (quote (f)) '(a ,(f)))\n",
	},
	"quasiquote": {
		role: "quotation",
		body: "(define (b) `(f) `(a ,(f)) `(a `,(f)) ``(a ,(f) ,,(g)) (quasiquote (a (unquote (f)))))\n",
		wantCalls: []expectedCallSite{
			{marker: "`(a ,(f)", site: "(f)", label: "f"},
			{marker: ",,(g)", site: "(g)", label: "g"},
			{marker: "(unquote (f)", site: "(f)", label: "f"},
		},
	},
	"unquote": {
		role:      "quotation",
		body:      "(define (b) (quasiquote (a (unquote (g)))))\n",
		wantCalls: []expectedCallSite{{marker: "(unquote (g)", site: "(g)", label: "g"}},
	},
	"unquote-splicing": {
		role: "quotation",
		body: "(define (b) `(a ,@(g)) (quasiquote (a (unquote-splicing (f)))))\n",
		wantCalls: []expectedCallSite{
			{marker: ",@(g)", site: "(g)", label: "g"},
			{marker: "(unquote-splicing (f)", site: "(f)", label: "f"},
		},
	},
	"syntax-rules": {
		role: "all-syntax-operands",
		body: "(define-syntax m (syntax-rules (lit) ((_ (f x)) (g x))))\n",
	},
	"import": {
		role:      "all-syntax-operands",
		body:      "(import (scheme base) (only (my lib) ext))\n(define (b) (f))\n",
		wantCalls: []expectedCallSite{{marker: "(b) (f)", site: "(f)", label: "f"}},
	},
	"export": {
		role:      "all-syntax-operands",
		body:      "(define-library (m) (export f (rename g h)) (begin (g)))\n",
		wantCalls: []expectedCallSite{{marker: "(begin (g)", site: "(g)", label: "g"}},
	},
	"include": {
		role:      "no-syntax-operands",
		body:      "(include \"extra.scm\")\n(define (b) (f))\n",
		wantCalls: []expectedCallSite{{marker: "(b) (f)", site: "(f)", label: "f"}},
	},
	"include-ci": {
		role:      "no-syntax-operands",
		body:      "(include-ci \"extra.scm\")\n(define (b) (g))\n",
		wantCalls: []expectedCallSite{{marker: "(b) (g)", site: "(g)", label: "g"}},
	},
	"cond-expand": {
		role: "clause-head-nested-data-and-body",
		body: "(define (b) (cond-expand ((and r7rs (library (scheme base))) (f)) (else (g))))\n",
		wantCalls: []expectedCallSite{
			{marker: "))) (f)", site: "(f)", label: "f"},
			{marker: "(else (g)", site: "(g)", label: "g"},
		},
	},
}

// Every registered Scheme special form has an explicit operand-role obligation
// driven from graph.SpecialForms("scheme"). Special forms, library names,
// binding lists, clause data, and quoted data never become call sites; only
// executable calls in initializers, updates, unquoted positions, and bodies
// count, each checked by exact site identity (byte span + callee/reason).
func TestSchemeSpecialFormsAndQuotationCallSites(t *testing.T) {
	const header = "(define (f) 1)\n(define (g) 2)\n"
	registered := slices.Collect(graph.SpecialForms("scheme"))
	if len(registered) == 0 {
		t.Fatal("graph.SpecialForms(scheme) returned no forms")
	}
	for _, form := range registered {
		tc, ok := schemeFormObligations[form]
		if !ok {
			t.Errorf("registered scheme special form %q has no obligation", form)
			continue
		}
		t.Run(form+"/"+tc.role, func(t *testing.T) {
			src := header + tc.body
			files := workspace{"a.scm": src}
			requireWellFormed(t, files)
			c := managed(t, files)
			assertExactCallSites(t, c, src, tc.wantCalls, tc.wantUnresolved)
		})
	}
	for form := range schemeFormObligations {
		if !slices.Contains(registered, form) {
			t.Errorf("scheme obligation for unregistered form %q", form)
		}
	}

	t.Run("dynamic-and-higher-order-forms", func(t *testing.T) {
		src := header + "(define (d fn) (fn) ((f)))\n"
		files := workspace{"a.scm": src}
		requireWellFormed(t, files)
		c := managed(t, files)
		assertExactCallSites(t, c, src,
			[]expectedCallSite{{marker: "((f)", site: "(f)", label: "f"}},
			[]expectedCallSite{
				{marker: "fn) (fn)", site: "(fn)", label: "unresolved_target"},
				{marker: "(fn) ((f))", site: "((f))", label: "dynamic_dispatch"},
			},
		)
	})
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
