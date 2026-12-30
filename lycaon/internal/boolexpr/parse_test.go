package boolexpr

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestParseOperatorPrecedence(t *testing.T) {
	// not binds tighter than and; and tighter than or.
	tree, err := Parse("a or b and not c")
	testutil.FailErr(t, "Parse failed", err)
	or, ok := tree.(Or)
	if !ok {
		t.Fatalf("root = %T", tree)
	}
	if _, ok := or.Left.(Ident); !ok {
		t.Fatalf("left = %T", or.Left)
	}
	and, ok := or.Right.(And)
	if !ok {
		t.Fatalf("right = %T", or.Right)
	}
	if _, ok := and.Right.(Not); !ok {
		t.Fatalf("and.right = %T", and.Right)
	}
}

func TestEvalDeMorganMetamorphic(t *testing.T) {
	env := func(name string) bool {
		switch name {
		case "stub_valid", "tool_is_state":
			return true
		default:
			return false
		}
	}
	a, err := Parse("not (stub_valid and tool_is_state)")
	testutil.FailErr(t, "Parse failed", err)
	b, err := Parse("not stub_valid or not tool_is_state")
	testutil.FailErr(t, "Parse failed", err)
	if Eval(a, env) != Eval(b, env) {
		t.Fatal("De Morgan equivalence failed for sample env")
	}
}

func TestParseRejectsInvalidInput(t *testing.T) {
	for _, expr := range []string{"", "1 + 2", "a = b"} {
		if _, err := Parse(expr); err == nil {
			t.Errorf("Parse(%q) want error", expr)
		}
	}
}

// A condition id carries whatever its parameterized value contains, so
// identifier text is not charset-restricted.
func TestParseAcceptsParameterizedIdentText(t *testing.T) {
	for _, expr := range []string{"var_equals:plan.status,draft", "a.b", "a[b]", "path_is:src/**"} {
		node, err := Parse(expr)
		testutil.FailErr(t, "Parse failed", err)
		ident, ok := node.(Ident)
		if !ok || ident.Name != expr {
			t.Fatalf("Parse(%q) = %#v want a single Ident", expr, node)
		}
	}
}

// ValidateSimpleIdents serves callers whose environment cannot reject an
// unknown name.
func TestValidateSimpleIdentsRejectsRichText(t *testing.T) {
	for _, expr := range []string{"a.b", "a[b]", "phase|length", "context.secrets"} {
		node, err := Parse(expr)
		testutil.FailErr(t, "Parse failed", err)
		if err := ValidateSimpleIdents(node); err == nil {
			t.Errorf("ValidateSimpleIdents(%q) want error", expr)
		}
	}
	node, err := Parse("stub_valid and var_truthy:x")
	testutil.FailErr(t, "Parse failed", err)
	if err := ValidateSimpleIdents(node); err != nil {
		t.Fatalf("plain names must pass: %v", err)
	}
}

// CollectIdents names exactly what Eval looks up, so validation and evaluation
// resolve the same names.
func TestCollectIdentsMatchesEvalLookup(t *testing.T) {
	node, err := Parse("var_equals:plan.status,draft and not stub_valid")
	testutil.FailErr(t, "Parse failed", err)
	var queried []string
	Eval(node, func(name string) bool {
		queried = append(queried, name)
		return true
	})
	idents := CollectIdents(node)
	if len(idents) != len(queried) {
		t.Fatalf("CollectIdents = %v, Eval queried %v", idents, queried)
	}
	for i := range idents {
		if idents[i] != queried[i] {
			t.Fatalf("CollectIdents[%d] = %q, Eval queried %q", i, idents[i], queried[i])
		}
	}
}

// Function-call syntax is not part of the grammar.
func TestParseRejectsCallForm(t *testing.T) {
	if _, err := Parse(`provider_hint_emitted("CODE")`); err == nil {
		t.Fatal("call form must not parse")
	}
}

func TestReadinessRequiresOnlyUnconditionalNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		expr string
		want []string
	}{
		{"plan and tests or waiver", nil},
		{"plan and (tests or waiver) and review", []string{"plan", "review"}},
		{"not (draft and blocked) and plan and not stale", []string{"plan"}},
	} {
		node, err := Parse(tc.expr)
		testutil.FailErr(t, "parse readiness", err)
		if got := Required(node); !slices.Equal(got, tc.want) {
			t.Errorf("Required(%q) = %v, want %v", tc.expr, got, tc.want)
		}
	}
}

func TestEvalKnownReportsOnlyUndecidedReads(t *testing.T) {
	t.Parallel()
	first := errors.New("plan unavailable")
	second := errors.New("checks unavailable")
	for _, tc := range []struct {
		expr  string
		reads []string
		want  bool
		err   error
	}{
		{"ready or plan and blocked", []string{"ready"}, true, nil},
		{"(ready or plan) and blocked", []string{"ready", "blocked"}, false, nil},
		{"plan and blocked", []string{"plan", "blocked"}, false, nil},
		{"not plan or ready", []string{"plan", "ready"}, true, nil},
		{"plan or checks", []string{"plan", "checks"}, false, first},
		{"ready and not checks", []string{"ready", "checks"}, false, second},
		{"blocked or plan", []string{"blocked", "plan"}, false, first},
		{"ready and not blocked", []string{"ready", "blocked"}, true, nil},
	} {
		node, err := Parse(tc.expr)
		testutil.FailErr(t, "parse condition", err)
		var reads []string
		got, err := EvalKnown(node, func(name string) (bool, error) {
			reads = append(reads, name)
			switch name {
			case "plan":
				return true, first
			case "checks":
				return false, second
			default:
				return name == "ready", nil
			}
		})
		if got != tc.want || !errors.Is(err, tc.err) || !slices.Equal(reads, tc.reads) {
			t.Errorf("%q = (%t, %v), read %v, want (%t, %v), read %v", tc.expr, got, err, reads, tc.want, tc.err, tc.reads)
		}
	}
}

func TestParseAcceptsUnicodeWhitespace(t *testing.T) {
	node, err := Parse("a\u00a0and\u00a0not\u2003(b\u3000or\u00a0c)")
	testutil.FailErr(t, "Parse with Unicode whitespace failed", err)
	and, ok := node.(And)
	if !ok {
		t.Fatalf("root = %T, want And", node)
	}
	if left, ok := and.Left.(Ident); !ok || left.Name != "a" {
		t.Fatalf("left = %#v, want Ident(a)", and.Left)
	}
	notNode, ok := and.Right.(Not)
	if !ok {
		t.Fatalf("right = %T, want Not", and.Right)
	}
	if _, ok := notNode.Expr.(Or); !ok {
		t.Fatalf("not.expr = %T, want Or", notNode.Expr)
	}
}
