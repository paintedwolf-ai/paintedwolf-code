package oar

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestMutationCandidateRejectionUsesStructuredFacts(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rules, err := loader.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	pipeline := NewGuardPipeline(rules, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolRejected)
	for _, tool := range []string{"write", "edit", "replace_lines", "code_rewrite"} {
		for _, state := range []string{"new", "existing", "unknown"} {
			t.Run(tool+"/"+state, func(t *testing.T) {
				gc := NewGuardContext()
				gc.Invocation.Tool = tool
				gc.ObservedRejectCode = policycode.MutationBrokeParse
				data := map[string]any{"path": "source", "parse_error": "line 2: missing token"}
				if state != "unknown" {
					data["mutation_new_path"] = state == "new"
				}
				gc.PutRejectData("MUTATION_BROKE_PARSE", data)
				result, err := pipeline.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
				testutil.FailErr(t, "evaluate", err)
				if !result.Enforced || result.Decision == nil || result.Decision.Code != policycode.MutationBrokeParse {
					t.Fatalf("missing mutation rejection: %#v", result)
				}

			})
		}
	}
}

func TestMutationCandidateRejectionUsesNativeOperation(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rules, err := loader.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	pipeline := NewGuardPipeline(rules, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolRejected)
	for _, operation := range []string{"write", "edit", "replace_lines", "code_rewrite"} {
		t.Run(operation, func(t *testing.T) {
			gc := NewGuardContext()
			gc.ObserveToolCall("command", map[string]any{"command": "fixture"})
			testutil.FailErr(t, "observe "+operation, gc.ObserveNativeOperation(bindNativeOperation(t, operation)))
			gc.ObservedRejectCode = policycode.MutationBrokeParse
			gc.PutRejectData("MUTATION_BROKE_PARSE", map[string]any{"path": "source", "parse_error": "line 2: missing token", "mutation_new_path": false})
			result, err := pipeline.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate", err)
			if !result.Enforced || result.Decision == nil || result.Decision.Code != policycode.MutationBrokeParse {
				t.Fatalf("missing mutation rejection: %#v", result)
			}

		})
	}
}
