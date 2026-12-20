package sourceparse

import (
	"fmt"
	"slices"
	"strings"
	"testing"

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

// Scheme special forms (definitions, bindings, quotation) are never call sites;
// only executable calls in initializers, unquoted positions and bodies count,
// each counted once.
func TestSchemeSpecialFormsAndQuotationCallSites(t *testing.T) {
	cases := []struct {
		name              string
		body              string
		wantCallsToF      int
		wantDynamic       int
		wantUnresolvedMax int
	}{
		{
			name:         "definition-and-body",
			body:         "(define (caller) (f))\n",
			wantCallsToF: 1,
		},
		{
			name:         "variable-initializer",
			body:         "(define v (f))\n",
			wantCallsToF: 1,
		},
		{
			name:         "formals-and-curried-define",
			body:         "(define (h a b) (f))\n(define ((curried a) b) (f))\n",
			wantCallsToF: 2,
		},
		{
			name:         "define-syntax-not-a-call",
			body:         "(define-syntax m (syntax-rules () ((_ x) x)))\n",
			wantCallsToF: 0,
		},
		{
			name:         "quoted-data-not-a-call",
			body:         "(define (q) '(f) '((f)) (quote (f)))\n",
			wantCallsToF: 0,
		},
		{
			name:         "quasiquote-and-unquote",
			body:         "(define (qq) `(f) `(a ,(f)) `(a ,@(f)) `(a `,(f)) (quasiquote (a (unquote (f)))))\n",
			wantCallsToF: 3,
		},
		{
			name:         "let-and-letrec-initializers-and-bodies",
			body:         "(define (b) (let ((x (f))) (let* ((y (f))) (letrec ((k (lambda () (f)))) (k)))))\n",
			wantCallsToF: 3,
		},
		{
			name:              "dynamic-and-higher-order-forms",
			body:              "(define (d fn) (fn) ((f)))\n",
			wantCallsToF:      1,
			wantDynamic:       1,
			wantUnresolvedMax: 2,
		},
	}
	const specialFormFilter = "spelling IN ('define','define-syntax','let','let*','letrec','lambda','quote','quasiquote','unquote','unquote-splicing','syntax-rules','cond','case','do')"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			files := workspace{"a.scm": "(define (f) 1)\n" + tc.body}
			requireWellFormed(t, files)
			c := managed(t, files)

			callStatus := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation IN ('calls','definitions') AND complete=0", 0)) != "0" {
				callStatus = 3
			}
			gotCalls := strings.TrimSpace(c.query(t, "SELECT count(*) FROM calls c JOIN definitions d ON d.id=c.callee_id WHERE d.name='f'", callStatus))
			if gotCalls != fmt.Sprintf("%d", tc.wantCallsToF) {
				t.Fatalf("calls to f = %s, want %d", gotCalls, tc.wantCallsToF)
			}

			uStatus := 0
			if strings.TrimSpace(c.query(t, "SELECT count(*) FROM coverage WHERE relation='unresolved_calls' AND complete=0", 0)) != "0" {
				uStatus = 3
			}
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE "+specialFormFilter, uStatus)); got != "0" {
				t.Fatalf("special forms recorded %s times in unresolved_calls", got)
			}
			if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls WHERE reason='dynamic_dispatch'", uStatus)); got != fmt.Sprintf("%d", tc.wantDynamic) {
				t.Fatalf("dynamic_dispatch count = %s, want %d", got, tc.wantDynamic)
			}
			if tc.wantUnresolvedMax == 0 {
				if got := strings.TrimSpace(c.query(t, "SELECT count(*) FROM unresolved_calls", uStatus)); got != "0" {
					t.Fatalf("unexpected unresolved_calls = %s, want 0", got)
				}
			}
		})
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
