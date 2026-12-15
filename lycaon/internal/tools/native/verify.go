package native

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/literaljson"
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
	// Never publish a parked, held, or background start receipt as a completed
	// save_as export! Inspect authoritative lifecycle facts even when raw JSON
	// does not decode as ProgramOutcome, and preserve the real job/result handle
	// (which can differ from ProgramID).
	var prog command.ProgramOutcome
	decoded := json.Unmarshal([]byte(raw), &prog) == nil
	if unsettled, handle := unsettledVerifyLifecycle(prog, decoded, tc); unsettled {
		return attachPendingVerifySaveAs(raw, saveAs, handle), nil
	}
	origin := scratchexport.OriginInput{
		Custody:           scratchexport.CustodyMixed,
		ExternalUntrusted: true,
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

func unsettledVerifyLifecycle(prog command.ProgramOutcome, decoded bool, tc tools.ToolContext) (bool, string) {
	unsettled := false
	handle := ""
	if tc.Effects.Out != nil {
		if tc.Effects.Out.Process != nil && strings.TrimSpace(tc.Effects.Out.Process.Handle) != "" {
			handle = strings.TrimSpace(tc.Effects.Out.Process.Handle)
			unsettled = true
		}
		if tc.Effects.Out.Completion != nil {
			cs := strings.ToLower(strings.TrimSpace(tc.Effects.Out.Completion.State))
			if cs == "parked" || cs == "held" || cs == "running" || cs == "pending" {
				unsettled = true
			}
		}
		if tc.Effects.Out.CommandProgram != nil {
			ps := strings.ToLower(strings.TrimSpace(string(tc.Effects.Out.CommandProgram.State)))
			if ps == "parked" || ps == "held" || ps == "running" || ps == "pending" {
				unsettled = true
			}
			if handle == "" {
				handle = strings.TrimSpace(tc.Effects.Out.CommandProgram.ID)
			}
		}
	}
	if decoded {
		state := strings.ToLower(strings.TrimSpace(prog.State))
		switch state {
		case "parked", "held", "running", "background", "pending":
			unsettled = true
		}
		if len(prog.BackgroundJobs) > 0 {
			unsettled = true
			if bgHandle := strings.TrimSpace(prog.BackgroundJobs[0].Handle); bgHandle != "" {
				handle = bgHandle
			}
		}
		if handle == "" {
			handle = strings.TrimSpace(prog.ProgramID)
		}
	}
	return unsettled, handle
}

func attachPendingVerifySaveAs(raw, relDest, handle string) string {
	pending := map[string]any{
		"path":   "@scratch/" + strings.TrimPrefix(strings.TrimSpace(relDest), "@scratch/"),
		"status": "pending",
	}
	if strings.TrimSpace(handle) != "" {
		pending["handle"] = handle
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err == nil && obj != nil {
		obj["save_as_pending"] = pending
		if encoded, mErr := literaljson.Marshal(obj); mErr == nil {
			return string(encoded)
		}
	}
	return raw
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
