package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
	"github.com/lycaon/lycaon/pkg/api"
)

// portablePythonRunner holds an optional live portablepython.Service for the
// direct `python` tool handler.
type portablePythonRunner struct {
	mu       sync.RWMutex
	service  *portablepython.Service
	boundary *sandbox.Boundary
	http     pythonhttp.HTTPAuthority
}

func (p *portablePythonRunner) SetService(svc *portablepython.Service) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.service = svc
	p.mu.Unlock()
}

func (p *portablePythonRunner) registerHTTP(deps httpaction.Deps) error {
	catalog, err := toolcontract.LanguageV1()
	if err != nil {
		return err
	}
	authority := pythonhttp.HTTPAuthority{Deps: deps}
	for _, limit := range catalog.Language.Limits {
		switch limit.ID {
		case "stream_bytes":
			authority.BufferedLimit = limit.Maximum
		case "stream_throughput_bytes":
			authority.StreamLimit = limit.Maximum
		}
	}
	if authority.BufferedLimit <= 0 || authority.StreamLimit <= 0 {
		return errors.New("missing HTTP response limits")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	authority.ReviewLoopback = p.http.ReviewLoopback
	p.http = authority
	return nil
}

func (p *portablePythonRunner) Service() *portablepython.Service {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.service
}

func (p *portablePythonRunner) Run(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
	if _, err := pythoncatalog.ValidateDirectToolArgs(args); err != nil {
		return "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": err.Error(), "tool": "python"})
	}
	svc, boundary, http := p.snapshot()
	if svc == nil {
		return "", errors.New("portable python runtime is not configured")
	}

	req := buildPortablePythonRequest(ctx, boundary, http, tc, "python", false)
	req.RawArgs = args
	resp, err := svc.ExecuteTool(ctx, req)
	if err != nil {
		return "", err
	}
	statePythonCardFacts(tc.Effects.Out, resp)
	encoded, err := json.Marshal(resp)
	if err != nil {
		return "", err
	}
	if tc.Effects.ReportTerminalStop != nil && resp.Stop != nil {
		tc.Effects.ReportTerminalStop(pythonTerminalRejection(resp))
	}
	return string(encoded), nil
}

func statePythonCardFacts(out *tools.ToolInvocationOut, resp *portablepython.ToolResponse) {
	if out == nil || resp == nil {
		return
	}
	switch {
	case resp.Stop != nil && resp.Stop.Code == pythonruntime.StopCancelled:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "interrupted"})
	case resp.Stop != nil:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "failed"})
		if code := strings.TrimSpace(string(resp.Stop.Code)); code != "" {
			out.StateCardFact(api.ActionFact{Kind: api.ActionFactStoppedBy, By: "host_stop", Code: code})
		}
	case resp.PreviewRecord != nil:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "completed"})
	case resp.ExitCode == 0 && !resp.CleanCompletion:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "failed"})
	case resp.ExitCode == 0:
		code := 0
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &code})
	default:
		code := resp.ExitCode
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "failed", ExitCode: &code})
	}
	if resp.DocumentEvidence != nil {
		if changed := pythonevidence.LandedFileCount(resp.DocumentEvidence.Publications()); changed > 0 {
			out.StateCardFact(api.ActionFact{Kind: api.ActionFactChanged, Files: changed})
		}
	}
	if receiptID := strings.TrimSpace(resp.ReceiptID); receiptID != "" {
		out.PythonReceiptID = receiptID
	}
}

// ExecuteCommand implements command.PythonRunner through the exact same
// trusted invocation builder as direct `python`, preserving the actual surface,
// session/call identity, profile command_effects, live editor bridge, host
// mutation door, and egress/approval policy while recording "command" as the
// initiating tool separately from Surface.
func (p *portablePythonRunner) ExecuteCommand(ctx context.Context, cmdReq command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	svc, boundary, http := p.snapshot()
	if svc == nil {
		return command.PythonExecutionResponse{}, errors.New("portable python runtime is not configured")
	}

	req := buildPortablePythonRequest(ctx, boundary, http, cmdReq.ToolCtx, "command", cmdReq.ReadOnly)
	req.Mode = cmdReq.Mode
	req.Code = cmdReq.Code
	req.Script = cmdReq.Script
	req.Module = cmdReq.Module
	req.CLI = cmdReq.CLI
	req.CWD = cmdReq.CWD
	req.Args = cmdReq.Args
	req.Env = cmdReq.Env
	req.Stdin = cmdReq.Stdin
	for i := range req.RootSpecs {
		if req.RootSpecs[i].ID == cmdReq.RootID {
			for j := range req.RootSpecs {
				req.RootSpecs[j].Default = i == j
			}
			break
		}
	}
	if len(req.Roots) == 0 && cmdReq.RootPath != "" {
		rootID := cmdReq.RootID
		if rootID == "" {
			rootID = "default"
		}
		root := pythondocuments.HostRootConfig{ID: rootID, Dir: cmdReq.RootPath, ReadOnly: req.ReadOnly}
		req.Roots = []pythondocuments.HostRootConfig{bindPythonRootPolicy(ctx, boundary, cmdReq.ToolCtx, root)}
		req.RootSpecs = []pythondocuments.RootSpec{{
			ID:       rootID,
			Label:    rootID,
			Default:  true,
			ReadOnly: req.ReadOnly,
		}}
		req.MutationDoor = native.NewPythonMutationDoor(cmdReq.ToolCtx, req.Roots)
	}

	resp, err := svc.ExecuteTool(ctx, req)
	if err != nil {
		return command.PythonExecutionResponse{}, err
	}
	out := command.PythonExecutionResponse{
		ExitCode: resp.ExitCode,
		Stdout:   resp.Stdout,
		Stderr:   resp.Stderr,
	}
	if resp.Stop != nil {
		out.Port = resp.Stop.Port
		out.ControlledHeader = resp.Stop.ControlledHeader
		out.StopCode = string(resp.Stop.Code)
		out.StopMsg = resp.Stop.Reason
		out.Redirects = resp.Stop.Redirects
		out.RedirectSecretReferences = resp.Stop.RedirectSecretReferences
		out.SecretRequestPosition = resp.Stop.SecretRequestPosition
	}
	return out, nil
}

func (p *portablePythonRunner) snapshot() (*portablepython.Service, *sandbox.Boundary, pythonhttp.HTTPAuthority) {
	if p == nil {
		return nil, nil, pythonhttp.HTTPAuthority{}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.service, p.boundary, p.http
}

// buildPortablePythonRequest is the single common trusted invocation builder
// shared by direct `python` and managed `command` Portable Python entries.
func buildPortablePythonRequest(
	ctx context.Context,
	boundary *sandbox.Boundary,
	http pythonhttp.HTTPAuthority,
	tc tools.ToolContext,
	initiatingTool string,
	readOnly bool,
) portablepython.ToolRequest {
	ctx = sandbox.WithSessionID(ctx, tc.Identity.SessionID)
	allowedEffects := resolvePythonAllowedEffects(ctx, boundary, tc)
	readOnly = readOnly || tc.Source.ReadOnly || tc.Source.AskMode || !allowedEffects.AllowMutation
	if tc.Identity.WorkerJobID != "" && tc.Source.WorkerBranchRoot == "" {
		readOnly = true
	}
	if readOnly {
		allowedEffects = &pythonadmission.AllowedEffects{}
	}
	roots, rootSpecs := buildPythonRoots(ctx, boundary, tc, readOnly)

	var mutationDoor pythondocuments.MutationDoor
	if len(roots) > 0 {
		mutationDoor = native.NewPythonMutationDoor(tc, roots)
	}
	editorBridge := newEditorDocumentsBridge(tc)

	http.Tool = tc
	return portablepython.ToolRequest{
		HTTP:           http,
		CallID:         tc.Identity.ToolCallID,
		SessionID:      tc.Identity.SessionID,
		Actor:          tc.Identity.Agent,
		View:           string(tc.Source.SourceWorkspaceKind),
		Surface:        tc.Turn.TurnSurfaceID,
		InitiatingTool: initiatingTool,
		ReadOnly:       readOnly,
		AllowedEffects: allowedEffects,
		Policy:         buildPythonSessionPolicy(tc, readOnly),
		Roots:          roots,
		RootSpecs:      rootSpecs,
		Editor:         editorBridge,
		MutationDoor:   mutationDoor,
	}
}

func buildPythonSessionPolicy(tc tools.ToolContext, readOnly bool) pythonadmission.PolicyEvaluator {
	return func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
		switch op.Family {
		case pythonruntime.EffectPreviewListener:
			if strings.TrimSpace(tc.Identity.SessionID) == "" || readOnly {
				return pythonadmission.PolicyDecision{
					Kind:      pythonruntime.DecisionStop,
					Condition: pythonadmission.ConditionEffectDenied,
					Reason:    "preview listener blocked: requires an active write-capable session",
				}
			}
			return pythonadmission.PolicyDecision{
				Kind:   pythonruntime.DecisionAllow,
				Reason: "supervised static preview listener permitted for session",
			}

		case pythonruntime.EffectSubprocess:
			return pythonadmission.PolicyDecision{
				Kind:      pythonruntime.DecisionStop,
				Condition: pythonadmission.ConditionEffectDenied,
				Reason:    fmt.Sprintf("%s not permitted by default python session policy", op.Family),
			}

		default:
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		}
	}
}

func mustCommandEffects(classes ...toolcontract.CommandEffectClass) toolcontract.CommandEffects {
	effects, err := toolcontract.NewCommandEffects(classes...)
	if err != nil {
		panic(err)
	}
	return effects
}

var (
	pyEffectReadOnly     = mustCommandEffects(toolcontract.CommandReadOnly)
	pyEffectMutation     = mustCommandEffects(toolcontract.CommandMutation)
	pyEffectExternalExec = mustCommandEffects(toolcontract.CommandExternalExec)
	pyEffectNetwork      = mustCommandEffects(toolcontract.CommandNetworkEgress)
	pyEffectAll          = mustCommandEffects(
		toolcontract.CommandReadOnly,
		toolcontract.CommandMutation,
		toolcontract.CommandExternalExec,
		toolcontract.CommandNetworkEgress,
	)
)

// resolvePythonAllowedEffects computes the effective command_effects posture
// from the active profile (via sandbox.Boundary) and turn surface (via
// surfacecatalog.RestrictCommandEffects), combined with tc.Source.ReadOnly and
// tc.Source.AskMode. Always fails closed when an effect is absent.
func resolvePythonAllowedEffects(ctx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext) *pythonadmission.AllowedEffects {
	hasProfile := boundary != nil
	hasSurface := tc.Turn.TurnSurfaceID != ""
	hasProfileOrSurface := hasProfile || hasSurface
	var allowed toolcontract.CommandEffects
	if hasProfile {
		if profileEffects, err := boundary.CommandEffects(ctx, tc.ProfileID()); err == nil {
			allowed = profileEffects
		} else {
			// Fail closed: an unresolved required profile MUST NEVER widen
			// effective permissions to pyEffectAll even when a surface is present.
			allowed = pyEffectReadOnly
		}
	} else if hasSurface {
		// No profile configured, but a surface was explicitly named: start
		// from full effects and let RestrictCommandEffects intersect.
		allowed = pyEffectAll
	}
	if hasSurface {
		if restricted, err := surfacecatalog.RestrictCommandEffects(allowed, tc.Turn.TurnSurfaceID); err == nil {
			allowed = restricted
		} else {
			// Unknown or invalid surface fails closed to read-only.
			allowed = pyEffectReadOnly
		}
	}

	var ae pythonadmission.AllowedEffects
	if hasProfileOrSurface {
		ae.AllowMutation = allowed.Allows(pyEffectMutation)
		ae.AllowNetworkEgress = allowed.Allows(pyEffectNetwork)
		ae.AllowExternalExec = allowed.Allows(pyEffectExternalExec)
	} else {
		ae.AllowMutation = true
		ae.AllowNetworkEgress = false
		ae.AllowExternalExec = false
	}

	if tc.Source.ReadOnly {
		ae.AllowMutation = false
	}
	if tc.Source.AskMode {
		ae.AllowMutation = false
		ae.AllowNetworkEgress = false
		ae.AllowExternalExec = false
	}

	return &ae
}

// formTools are callable tools that run through their native command form.
var formTools = []struct {
	name string
	argv func(map[string]any) []string
}{
	{"summarize", toolreach.SummarizeArgv},
	{"survey_repo", toolreach.SurveyRepoArgv},
	{"code_rewrite", toolreach.CodeRewriteArgv},
}

func registerCommandToolsWithPython(
	reg *tools.DefaultRegistry,
	runner *hostcmd.Runner,
	boundary *sandbox.Boundary,
	pythonSvc *portablepython.Service,
	commandTool **command.CommandTool,
	verifyTool **native.VerifyTool,
	commandOutputTool **command.CommandOutputTool,
	commandStopTool **command.CommandStopTool,
	pythonRunner **portablePythonRunner,
) error {
	service, err := hostprocess.New()
	if err != nil {
		return err
	}
	ft := command.NewCommandFailureTracker()
	hostUtilities, err := hostenv.NewOwners(hostos.Host{}, time.Now, boundary)

	if err != nil {
		return err
	}
	pyHandler := &portablePythonRunner{service: pythonSvc, boundary: boundary}
	if pythonRunner != nil {
		*pythonRunner = pyHandler
	}
	programs := &command.ProgramRuntime{
		Registry:       reg,
		Boundary:       boundary,
		Supervisor:     &command.ProgramSupervisor{},
		Evaluate:       commandprogram.Evaluate,
		Ports:          service,
		FailureTracker: ft,
		PortablePython: pyHandler,
		Builtins: func(tc tools.ToolContext, nested commandprogram.NestedCommand, bound command.NativeBindings) map[string]commandprogram.OperationDispatcher {
			return hostUtilities.Builtins(tc, nested, bound)
		},
	}
	*commandTool = &command.CommandTool{Runner: runner, Boundary: boundary, FailureTracker: ft, Programs: programs}
	*verifyTool = &native.VerifyTool{Programs: programs, Inputs: native.ExecutionRevisions{Boundary: boundary}}
	*commandOutputTool = &command.CommandOutputTool{}
	*commandStopTool = &command.CommandStopTool{}
	if err := reg.Register("command", (*commandTool).Run); err != nil {
		return err
	}
	if err := reg.Register("python", pyHandler.Run); err != nil {
		return err
	}
	if err := reg.Register("verify", (*verifyTool).Run); err != nil {
		return err
	}
	if err := reg.Register("command_output", (*commandOutputTool).Run); err != nil {
		return err
	}
	return reg.Register("command_stop", (*commandStopTool).Run)
}
