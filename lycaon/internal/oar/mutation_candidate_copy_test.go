package oar

import (
	"context"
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

func TestMutationBrokeParseFixEndsWithCompleteActionAcrossSurfaces(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	testutil.FailErr(t, "loader", err)
	rules, err := loader.LoadDir(hintsDir(t))
	testutil.FailErr(t, "load", err)
	pipeline := NewGuardPipeline(rules, loader, NewCounterStore())
	pipeline.EnableAnchor(AnchorToolRejected)

	cases := []struct {
		name           string
		tool           string
		commandSurface bool
		teeReachable   bool
		program        bool
	}{
		{name: "direct_mutation_surface", tool: "replace_lines", commandSurface: false, teeReachable: false},
		{name: "command_surface_with_tee", tool: "command", commandSurface: true, teeReachable: true},
		{name: "command_surface_without_tee", tool: "command", commandSurface: true, teeReachable: false},
		{name: "python_program_with_tee", tool: "python", program: true, teeReachable: true},
		{name: "python_program_without_tee", tool: "python", program: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gc := NewGuardContext()
			gc.Invocation.Tool = tc.tool
			gc.ObservedRejectCode = policycode.MutationBrokeParse
			RegisterRecoveryProvider(gc, KeyCommandTeeReachable, func(*GuardContext) bool { return tc.teeReachable })
			gc.PutRejectData("MUTATION_BROKE_PARSE", map[string]any{
				"path":                     "app.py",
				"parse_error":              "line 2: missing token",
				"mutation_new_path":        false,
				"syntax_override_commands": "tee",
				"program_effects_final":    tc.program,
			})
			result, err := pipeline.EvaluateBlock(context.Background(), AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate", err)
			if !result.Enforced || result.Decision == nil || result.Decision.Code != policycode.MutationBrokeParse {
				t.Fatalf("missing mutation rejection: %#v", result)
			}
			fix := strings.TrimSpace(result.Decision.Copy["fix"])
			if fix == "" {
				t.Fatal("rendered fix is empty")
			}
			if strings.HasSuffix(fix, ",") || !strings.HasSuffix(fix, ".") {
				t.Fatalf("rendered fix ends mid-sentence: %q", fix)
			}
			if !strings.Contains(strings.ToLower(fix), "syntax") && !strings.Contains(strings.ToLower(fix), "fix") && !strings.Contains(strings.ToLower(fix), "edit") && !strings.Contains(strings.ToLower(fix), "write") {
				t.Fatalf("%s: rendered fix lost correction action: %q", tc.name, fix)
			}
			hasTee := strings.Contains(fix, "tee")
			wantTee := (tc.commandSurface || tc.program) && tc.teeReachable
			if hasTee != wantTee {
				t.Fatalf("%s: fix tee offer = %v, want %v: %q", tc.name, hasTee, wantTee, fix)
			}
			if offered := strings.Contains(fix, "`syntax_override_reason`"); offered != (!tc.commandSurface && !tc.program) {
				t.Fatalf("%s: an argument the call lacks is offered, or its own is not: %q", tc.name, fix)
			}
		})
	}
}
