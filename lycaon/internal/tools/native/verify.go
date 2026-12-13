package native

import (
	"context"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// VerifyTool runs the selected project check through the command program runtime.
type VerifyTool struct {
	MatchingChild   func(context.Context, string, string, string, string) (string, error)
	SingleChild     func(context.Context, string, string) (string, error)
	ChildReceipt    func(context.Context, string, string, string) (invocation.VerificationChild, error)
	Progress        progress.Store
	RootSession     func(context.Context, string) string
	Inputs          ExecutionRevisions
	Programs        *command.ProgramRuntime
	DeclaredCommand command.DeclaredVerifyCommand
	DeclaredRecipe  command.DeclaredVerifyRecipe
}

func (t *VerifyTool) Run(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
	if item, ok := args["objective_id"].(string); ok && item != "" {
		return t.verifyObjective(ctx, item, args, tc)
	}
	declared, declaredRuntime := t.resolveDeclaredRecipe(tc.ActiveRootPath())
	priorRequested := tc.Effects.RequestedArgs
	requested := priorRequested
	if requested == nil {
		requested = command.CanonicalToolArgs(tc, args)
	}
	if err := rejectDeclaredCommandOverride(declared, requested); err != nil {
		return "", err
	}
	callRuntime, hasCallRuntime, err := extractVerifyPythonRuntime(args)
	if err != nil {
		return "", err
	}
	if !hasCallRuntime && priorRequested != nil {
		if prevRuntime, hasPrev, prevErr := extractVerifyPythonRuntime(priorRequested); prevErr == nil && hasPrev {
			callRuntime, hasCallRuntime = prevRuntime, true
		}
	}
	program := maps.Clone(args)
	if program == nil {
		program = map[string]any{}
	}
	if declared != "" {
		if hasCallRuntime && callRuntime != declaredRuntime {
			return "", toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
				"field":     "python_runtime",
				"declared":  declaredRuntime,
				"requested": callRuntime,
				"reason":    "per-call python_runtime conflicts with declared verify recipe",
			})
		}
		if source, _ := program["command"].(string); strings.TrimSpace(source) == "" {
			program["command"] = declared
		}
		program["python_runtime"] = declaredRuntime
		requested = maps.Clone(requested)
		if requested == nil {
			requested = map[string]any{}
		}
		requested["command"] = declared
		requested["python_runtime"] = declaredRuntime
		projectDir := tc.ActiveRootPath()
		ctx = command.WithPreLaunchCheck(ctx, func() error {
			curDeclared, curRuntime := t.resolveDeclaredRecipe(projectDir)
			if curDeclared == "" || !commandsurface.SameCommandLine(curDeclared, declared) || curRuntime != declaredRuntime {
				return toolrejection.RejectInvalidArguments("POLICY_CONTEXT_CHANGED", map[string]any{
					"tool":             "verify",
					"declared_runtime": declaredRuntime,
					"current_runtime":  curRuntime,
					"recipe_removed":   curDeclared == "",
					"reason":           "declared verify recipe changed while awaiting approval",
				})
			}
			return nil
		})
	} else if source, _ := program["command"].(string); strings.TrimSpace(source) == "" {
		return "", &toolrejection.ToolReject{Code: "VERIFY_COMMAND_UNDECLARED"}
	}
	tc.Effects.RequestedArgs = requested
	tc.Execution.VerificationCheck = true
	return t.Programs.Run(ctx, "verify", program, tc)
}

func (t *VerifyTool) resolveDeclaredRecipe(projectDir string) (string, string) {
	if t.DeclaredRecipe != nil {
		cmd, runtime := t.DeclaredRecipe(projectDir)
		cmd = strings.TrimSpace(cmd)
		runtime = strings.TrimSpace(runtime)
		if cmd != "" && runtime == "" {
			runtime = command.PythonRuntimePath
		}
		return cmd, runtime
	}
	if t.DeclaredCommand != nil {
		cmd := strings.TrimSpace(t.DeclaredCommand(projectDir))
		if cmd != "" {
			return cmd, command.PythonRuntimePath
		}
	}
	return "", ""
}

func extractVerifyPythonRuntime(args map[string]any) (string, bool, error) {
	raw, present := args["python_runtime"]
	if !present || raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", true, toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{
			"field":    "python_runtime",
			"expected": "auto, bundled, or path",
		})
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false, nil
	}
	if _, err := command.ParsePythonRuntime(trimmed); err != nil {
		return "", true, err
	}
	return trimmed, true, nil
}

func rejectDeclaredCommandOverride(declared string, args map[string]any) error {
	if declared == "" {
		return nil
	}
	requested, _ := args["command"].(string)
	if strings.TrimSpace(requested) == "" || commandsurface.SameCommandLine(requested, declared) {
		return nil
	}
	return &toolrejection.ToolReject{Code: "VERIFY_DECLARED_COMMAND_OVERRIDE", Data: map[string]any{
		"declared": declared, "requested": requested,
	}}
}
