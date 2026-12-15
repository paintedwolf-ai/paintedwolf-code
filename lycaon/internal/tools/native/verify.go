package native

import (
	"context"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/scratchexport"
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
	saveAs, hasSaveAs, saveErr := tools.SaveAsArg(args)
	if saveErr != nil {
		return "", saveErr
	}
	if hasSaveAs {
		effect, replayed, preErr := tools.PreflightSaveAs(ctx, tc, "verify", saveAs)
		if preErr != nil {
			return "", preErr
		}
		if replayed != nil {
			return tools.FormatReplayedSaveAs(replayed)
		}
		saveAs = effect.RelPath
	}
	if item, ok := args["objective_id"].(string); ok && item != "" {
		raw, err := t.verifyObjective(ctx, item, args, tc)
		if err != nil || !hasSaveAs {
			return raw, err
		}
		return publishVerifySaveAs(ctx, tc, saveAs, raw)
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
	delete(program, scratchexport.SaveAsArgName)
	if source, _ := program["command"].(string); strings.TrimSpace(source) == "" {
		if declared == "" {
			return "", &toolrejection.ToolReject{Code: "VERIFY_COMMAND_UNDECLARED"}
		}
		program["command"] = declared
	}
	tc.Execution.VerificationCheck = true
	raw, err := t.Programs.Run(ctx, "verify", program, tc)
	if err != nil || !hasSaveAs {
		return raw, err
	}
	return publishVerifySaveAs(ctx, tc, saveAs, raw)
}

func publishVerifySaveAs(ctx context.Context, tc tools.ToolContext, saveAs, raw string) (string, error) {
	origin := scratchexport.OriginInput{
		Custody:           scratchexport.CustodyLocal,
		SourceTool:        "verify",
		ExactMappingValid: false,
	}
	meta := map[string]any{"tool": "verify"}
	if tc.Effects.Out != nil && tc.Effects.Out.SourceRun != nil {
		meta["verdict"] = tc.Effects.Out.SourceRun.Verdict
		meta["exit_code"] = tc.Effects.Out.SourceRun.ExitCode
	}
	return tools.PublishSingleJSONResponse(ctx, tc, saveAs, raw, origin, meta)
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
