package runstate_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// Every detail field a policy declares as review identity distinguishes two
// diagnostics of that code, and its list values compare as sets.
func TestReviewIdentityFollowsEveryDeclaredField(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "guidance.LoadHintConfigStock failed", err)
	declared := 0
	for code, entry := range cfg.HintCodes {
		for _, field := range entry.ReviewIdentity {
			declared++
			first := runstate.ReviewDiagnosticIdentity(code, map[string]any{field: []any{"a", "b"}})
			if first == "" {
				t.Fatalf("%s: declared field %s gives no identity", code, field)
			}
			if first != runstate.ReviewDiagnosticIdentity(code, map[string]any{field: []any{"b", "a"}}) {
				t.Fatalf("%s: order of %s changed the identity", code, field)
			}
			if first == runstate.ReviewDiagnosticIdentity(code, map[string]any{field: []any{"a", "c"}}) {
				t.Fatalf("%s: a different %s kept the identity", code, field)
			}
			if first != runstate.ReviewDiagnosticIdentity(code, map[string]any{field: []any{"a", "b"}, "undeclared " + field: "x"}) {
				t.Fatalf("%s: an undeclared field changed the identity", code)
			}
		}
		if len(entry.ReviewIdentity) == 0 && runstate.ReviewDiagnosticIdentity(code, map[string]any{"field": "x", "reason": "y"}) != "" {
			t.Fatalf("%s declares no review identity but its details gave one", code)
		}
	}
	if declared == 0 {
		t.Fatal("no policy declares a review identity")
	}
}
