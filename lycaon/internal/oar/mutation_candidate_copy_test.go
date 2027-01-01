package oar

import (
	"context"
	"maps"
	"strings"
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
	for _, tool := range []string{"write", "restore_version"} {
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
	for _, operation := range []string{"write"} {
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

func TestMutationBrokeParseFixEndsWithCompleteActionAcrossSurfaces(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rules, err := loader.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	pipeline := NewGuardPipeline(rules, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolRejected)

	cases := []struct {
		name    string
		tool    string
		code    policycode.Code
		offered bool
		lacks   map[string]any
		want    bool
	}{
		{name: "command", tool: "command", code: policycode.MutationBrokeParse, offered: true, want: true},
		{name: "python", tool: "python", code: policycode.MutationBrokeParse, offered: true, want: true},
		{name: "a call without the argument", tool: "restore_version", code: policycode.MutationBrokeParse},
		{name: "a repair that does not improve", tool: "command", code: policycode.MutationRepairNotImproved, offered: true, want: true},
		{name: "a parser timeout", tool: "command", code: policycode.MutationParseIncomplete, offered: true, lacks: map[string]any{"parse_timed_out": true}, want: true},
		{name: "a canceled call", tool: "command", code: policycode.MutationParseIncomplete, offered: true, lacks: map[string]any{"parse_canceled": true}},
		{name: "a failed parser", tool: "python", code: policycode.MutationParseFailed, offered: true, want: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Invocation.Tool = tc.tool
			gc.ObservedRejectCode = tc.code
			RegisterRecoveryProvider(gc, KeySyntaxOverrideOffered, func(*GuardContext) bool { return tc.offered })
			data := map[string]any{"path": "app.py", "parse_error": "line 2: missing token", "mutation_new_path": false}
			maps.Copy(data, tc.lacks)
			gc.PutRejectData(tc.code.String(), data)
			result, err := pipeline.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate", err)
			if !result.Enforced || result.Decision == nil || result.Decision.Code != tc.code {
				t.Fatalf("missing mutation rejection: %#v", result)
			}
			fix := strings.TrimSpace(result.Decision.Copy["fix"])
			if fix == "" {
				t.Fatal("rendered fix is empty")
			}
			if strings.HasSuffix(fix, ",") || !strings.HasSuffix(fix, ".") {
				t.Fatalf("rendered fix ends mid-sentence: %q", fix)
			}
			if offered := strings.Contains(fix, "`syntax_override_reason`"); offered != tc.want {
				t.Fatalf("argument offered = %v, want %v: %q", offered, tc.want, fix)
			}
		})
	}
}
