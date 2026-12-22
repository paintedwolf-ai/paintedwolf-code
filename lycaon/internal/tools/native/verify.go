package native

import (
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/progress"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/observability/cmddiag"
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
	if hasSaveAs {
		tc.Execution.PendingSaveAs = saveAs
	}
	raw, err := t.Programs.Run(ctx, "verify", program, tc)
	if err != nil || !hasSaveAs {
		return raw, err
	}
	return publishVerifySaveAs(ctx, tc, saveAs, raw)
}

func publishVerifySaveAs(ctx context.Context, tc tools.ToolContext, saveAs, raw string) (string, error) {
	// If pending-export persistence already failed before relinquishing control,
	// return the running/parked response with its export_error intact without
	// attaching a contradictory save_as_pending promise.
	var probe map[string]any
	if json.Unmarshal([]byte(raw), &probe) == nil && probe != nil {
		if _, hasExportErr := probe["export_error"]; hasExportErr {
			return raw, nil
		}
	}
	// Never publish a parked, held, or background start receipt as a completed
	// save_as export! Inspect authoritative lifecycle facts even when raw JSON
	// does not decode as ProgramOutcome, distinguish settled from running when
	// a handle remains, and retain the actual result/job handle ahead of ProgramID.
	if unsettled, handle := UnsettledVerifyLifecycle(raw, tc); unsettled {
		if metaDir := strings.TrimSpace(tc.Host.SessionScratchExportMetaDir); metaDir != "" {
			if programID := verifyProgramID(raw, tc); programID != "" {
				if _, hasOwner, loadErr := scratchexport.LoadPendingVerifyBinding(metaDir, programID); loadErr != nil || !hasOwner {
					err := loadErr
					if err == nil {
						err = scratchexport.ErrOutcomePersistence
					}
					return scratchexport.AttachPendingExportFailure(raw, saveAs, err), nil
				}
			}
		}
		return attachPendingVerifySaveAs(raw, saveAs, handle), nil
	}
	origin := scratchexport.OriginInput{
		Custody:           scratchexport.CustodyMixed,
		ExternalUntrusted: true,
		SourceTool:        "verify",
		ExactMappingValid: false,
	}
	meta := map[string]any{"tool": "verify"}
	var facts tools.SingleJSONExportFacts
	var prog command.ProgramOutcome
	if json.Unmarshal([]byte(raw), &prog) == nil {
		if prog.State != "" {
			meta["state"] = prog.State
		}
		if prog.Outcome != "" {
			meta["outcome"] = prog.Outcome
		}
		if prog.Status != 0 {
			meta["status"] = prog.Status
		}
		if prog.StopCode != "" {
			meta["stop_code"] = prog.StopCode
		}
		if prog.Truncated {
			meta["truncated"] = true
			facts.ProducerTruncated = true
		}
		if len(prog.BackgroundJobs) > 0 {
			meta["background_jobs"] = prog.BackgroundJobs
		}
	}
	if tc.Effects.Out != nil && tc.Effects.Out.SourceRun != nil {
		meta["verdict"] = tc.Effects.Out.SourceRun.Verdict
		meta["exit_code"] = tc.Effects.Out.SourceRun.ExitCode
	}
	return tools.PublishSingleJSONResponse(ctx, tc, saveAs, raw, origin, meta, facts)
}

func verifyProgramID(raw string, tc tools.ToolContext) string {
	if tc.Effects.Out != nil && tc.Effects.Out.CommandProgram != nil {
		if id := strings.TrimSpace(tc.Effects.Out.CommandProgram.ID); id != "" {
			return id
		}
	}
	var prog command.ProgramOutcome
	if json.Unmarshal([]byte(raw), &prog) == nil {
		if id := strings.TrimSpace(prog.ProgramID); id != "" {
			return id
		}
	}
	var running command.RunningProgramResult
	if json.Unmarshal([]byte(raw), &running) == nil {
		if id := strings.TrimSpace(running.ProgramID); id != "" {
			return id
		}
	}
	return ""
}

// isUnsettledLifecycleState classifies non-empty lifecycle states using the
// authoritative terminal-state table so any unknown in-flight state fails
// closed as unsettled rather than being published as complete.
func isUnsettledLifecycleState(s string) bool {
	norm := strings.ToLower(strings.TrimSpace(s))
	if norm == "" {
		return false
	}
	return !cmddiag.IsTerminalState(norm)
}

// UnsettledVerifyLifecycle reports whether a verify response represents an
// unsettled (parked, held, running, or background) operation and returns the
// authoritative result/job handle ahead of ProgramID. A terminal parent program
// never remains pending merely because surviving background jobs or handles exist.
func UnsettledVerifyLifecycle(raw string, tc tools.ToolContext) (bool, string) {
	unsettled := false
	var running command.RunningProgramResult
	runningDecoded := json.Unmarshal([]byte(raw), &running) == nil
	var prog command.ProgramOutcome
	progDecoded := json.Unmarshal([]byte(raw), &prog) == nil

	if tc.Effects.Out != nil {
		if tc.Effects.Out.Process != nil && tc.Effects.Out.Process.Running {
			unsettled = true
		}
		if tc.Effects.Out.Completion != nil && isUnsettledLifecycleState(tc.Effects.Out.Completion.State) {
			unsettled = true
		}
		if tc.Effects.Out.CommandProgram != nil && isUnsettledLifecycleState(string(tc.Effects.Out.CommandProgram.State)) {
			unsettled = true
		}
	}
	if runningDecoded && isUnsettledLifecycleState(running.State) {
		unsettled = true
	}
	if progDecoded && isUnsettledLifecycleState(prog.State) {
		unsettled = true
	}
	if !unsettled {
		return false, ""
	}

	// Retain actual result/job handle ahead of ProgramID.
	if tc.Effects.Out != nil {
		if tc.Effects.Out.Completion != nil {
			if h := strings.TrimSpace(tc.Effects.Out.Completion.ResultHandle); h != "" {
				return true, h
			}
		}
	}
	if runningDecoded {
		if h := strings.TrimSpace(running.Handle); h != "" {
			return true, h
		}
	}
	if progDecoded && len(prog.BackgroundJobs) > 0 {
		if h := strings.TrimSpace(prog.BackgroundJobs[0].Handle); h != "" {
			return true, h
		}
	}
	if tc.Effects.Out != nil {
		if tc.Effects.Out.Process != nil && tc.Effects.Out.Process.Running {
			if h := strings.TrimSpace(tc.Effects.Out.Process.Handle); h != "" {
				return true, h
			}
		}
		if tc.Effects.Out.Completion != nil {
			if h := strings.TrimSpace(tc.Effects.Out.Completion.ResourceID); h != "" {
				return true, h
			}
		}
		if tc.Effects.Out.CommandProgram != nil {
			if h := strings.TrimSpace(tc.Effects.Out.CommandProgram.ID); h != "" {
				return true, h
			}
		}
	}
	if progDecoded {
		if h := strings.TrimSpace(prog.ProgramID); h != "" {
			return true, h
		}
	}
	if runningDecoded {
		if h := strings.TrimSpace(running.ProgramID); h != "" {
			return true, h
		}
	}
	return true, ""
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
