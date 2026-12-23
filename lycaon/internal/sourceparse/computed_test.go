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
