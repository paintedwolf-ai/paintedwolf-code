package native

import (
	"context"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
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
}

func (t *VerifyTool) Run(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
	if item, ok := args["objective_id"].(string); ok && item != "" {
		return t.verifyObjective(ctx, item, args, tc)
	}
	declared := ""
	if t.DeclaredCommand != nil {
		declared = strings.TrimSpace(t.DeclaredCommand(tc.ActiveRootPath()))
	}
	requested := tc.Effects.RequestedArgs
	if requested == nil {
		requested = command.CanonicalToolArgs(tc, args)
	}
	if err := rejectDeclaredCommandOverride(declared, requested); err != nil {
		return "", err
	}
	tc.Effects.RequestedArgs = requested
	program := maps.Clone(args)
	if program == nil {
		program = map[string]any{}
	}
	if source, _ := program["command"].(string); strings.TrimSpace(source) == "" {
		if declared == "" {
			return "", &toolrejection.ToolReject{Code: policycode.VerifyCommandUndeclared}
		}
		program["command"] = declared
	}
	tc.Execution.VerificationCheck = true
	return t.Programs.Run(ctx, "verify", program, tc)
}

func rejectDeclaredCommandOverride(declared string, args map[string]any) error {
	if declared == "" {
		return nil
	}
	requested, _ := args["command"].(string)
	if strings.TrimSpace(requested) == "" || commandsurface.SameCommandLine(requested, declared) {
		return nil
	}
	return &toolrejection.ToolReject{Code: policycode.VerifyDeclaredCommandOverride, Data: map[string]any{
		"declared": declared, "requested": requested,
	}}
}
