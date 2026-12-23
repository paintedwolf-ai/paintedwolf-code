package command_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// The installed program that runs in place of a native form answers to the
// project's write rules as that form would: every catalogued command that can
// only write is refused before its program starts, and one that only reads runs.
func TestInstalledProgramKeepsTheWriteItsNativeFormDeclares(t *testing.T) {
	reg := conditions.NewRegistry()
	testutil.FailErr(t, "register conditions", conditions.RegisterCoreConditions(reg, conditions.CoreDeps{}))
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load command catalog", err)
	mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)

	run := func(t *testing.T, program string, rule bool) (started, refused bool) {
		t.Helper()
		f := newProgramFixture(t)
		f.Configure = func(tc *tools.ToolContext) {
			tc.Effects.EvaluateNativeRules = func(_ context.Context, bound toolcontract.BoundOperation, args map[string]any) error {
				writes, err := reg.Evaluate("tool_is_write", conditions.EvalContext{ToolName: bound.Definition().ReadOnlyFacts().Identity, ToolArgs: args, NativeOperation: &bound})
				if err != nil || !writes || !rule {
					return err
				}
				return &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied, Data: map[string]any{}}
			}
		}
		out, err := f.call(t, t.Context(), program)
		if reject := toolrejection.AsToolReject(err); err != nil && reject == nil {
			testutil.FailErr(t, program, err)
		}
		if out != "" {
			outcome := decodeOutcome(t, out)
			started = outcome.Stdout == "started\n"
			refused = outcome.Refusal != nil && outcome.Refusal.Code == policycode.ApprovalRuleDenied.String()
		}
		return started, refused
	}

	writers, readers := 0, 0
	for _, spec := range catalog.Commands {
		if spec.ProgramSelector || spec.Unsupported.Code != policycode.CommandOptionUnsupported.String() || strings.Contains(spec.Name, " ") {
			continue
		}
		modes := make([]bool, 0, len(spec.Effects))
		for _, requirement := range spec.Effects {
			effects, err := requirement.CommandEffects(nil)
			if err != nil {
				modes = nil
				break
			}
			modes = append(modes, effects.Allows(mutation))
		}
		if len(modes) == 0 || slices.Contains(modes, true) == slices.Contains(modes, false) {
			continue // The mode, not the command, decides.
		}
		testutil.FailErr(t, "install "+spec.Name, os.WriteFile(filepath.Join(bin, spec.Name), []byte("#!/bin/sh\necho started\n"), 0o755))
		program := strings.Join(append([]string{spec.Name}, spec.Unsupported.Words...), " ")
		// A subtest releases its fixture before the next command starts.
		t.Run(spec.Name, func(t *testing.T) {
			if started, _ := run(t, program, false); !started {
				return // The host evaluates this name itself.
			}
			started, refused := run(t, program, true)
			if writes := modes[0]; started == writes || refused != writes {
				t.Errorf("%s under a write rule: started = %t, refused = %t, want a refusal = %t", program, started, refused, writes)
			}
			if modes[0] {
				writers++
			} else {
				readers++
			}
		})
	}
	if writers < 5 || readers < 5 {
		t.Fatalf("covered %d writers and %d readers", writers, readers)
	}
}
