package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/guidance"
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
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
	"github.com/lycaon/lycaon/pkg/api"
)

// PortablePythonRunner holds an optional live portablepython.Service for the
// direct `python` tool handler and command-stage Python execution.
type PortablePythonRunner struct {
	mu       sync.RWMutex
	service  *portablepython.Service
	boundary *sandbox.Boundary
	http     pythonhttp.HTTPAuthority
	secrets  *toolexecution.Secrets
}

// NewPortablePythonRunner constructs the production toolhost Python runner used
// by command registration and staged-engine contract qualification.
func NewPortablePythonRunner(
	svc *portablepython.Service,
	boundary *sandbox.Boundary,
	secrets *toolexecution.Secrets,
	httpAuth pythonhttp.HTTPAuthority,
) *PortablePythonRunner {
	return &PortablePythonRunner{
		service:  svc,
		boundary: boundary,
		http:     httpAuth,
		secrets:  secrets,
	}
}

func (p *PortablePythonRunner) SetService(svc *portablepython.Service) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.service = svc
	p.mu.Unlock()
}

func (p *PortablePythonRunner) registerHTTP(deps httpaction.Deps) error {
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

func (p *PortablePythonRunner) Service() *portablepython.Service {
	if p == nil {
		return nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.service
}

func (p *PortablePythonRunner) Run(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
	validated, err := pythoncatalog.ValidateDirectToolArgs(args)
	if err != nil {
		return "", toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": err.Error(), "tool": "python"})
	}
	svc, boundary, http, secrets := p.snapshot()
	if svc == nil {
		return "", errors.New("portable python runtime is not configured")
	}

	resolvedArgs := make(map[string]any, len(args))
	for k, v := range args {
		resolvedArgs[k] = v
	}
	if validated.Cwd != "" {
		guestCwd, err := resolvePythonGuestPath(tc, validated.Cwd, false)
		if err != nil {
			return "", err
		}
		resolvedArgs["cwd"] = guestCwd
	}
	if validated.Script != "" {
		guestScript, err := resolvePythonGuestPath(tc, validated.Script, true)
		if err != nil {
			return "", err
		}
		resolvedArgs["script"] = guestScript
	}

	req := buildPortablePythonRequest(ctx, boundary, http, secrets, tc, "python", false)
	req.RawArgs = resolvedArgs

	env, err := guestEnvironment(ctx, secrets, tc, buildPythonFolderEnv(tc))
	if err != nil {
		return "", err
	}
	req.Env = env
	resp, err := executePortablePython(ctx, svc, tc, req)
	if err != nil {
		return "", err
	}
	recordDirectPythonPlaces(tc.Effects.Out, resp)
	var terminalReject *toolrejection.ToolReject
	stopCode := ""
	if resp.Stop != nil {
		terminalReject = pythonTerminalRejectionForTurn(resp, tc)
		stopCode = terminalReject.Code
	}
	statePythonCardFactsWithCode(tc.Effects.Out, resp, stopCode)
	encoded, err := json.Marshal(resp)
	if err != nil {
		return "", err
	}
	if tc.Effects.ReportTerminalStop != nil && terminalReject != nil {
		tc.Effects.ReportTerminalStop(terminalReject)
	}
	return string(encoded), nil
}

func statePythonCardFactsWithCode(out *tools.ToolInvocationOut, resp *portablepython.ToolResponse, overrideStopCode string) {
	if out == nil || resp == nil {
		return
	}
	switch {
	case resp.Stop != nil && resp.Stop.Code == pythonruntime.StopCancelled:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "interrupted"})
	case resp.Stop != nil:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: "failed"})
		code := strings.TrimSpace(overrideStopCode)
		if code == "" {
			code = strings.TrimSpace(string(resp.Stop.Code))
		}
		if code != "" {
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
func (p *PortablePythonRunner) ExecuteCommand(ctx context.Context, cmdReq command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	svc, boundary, http, secrets := p.snapshot()
	if svc == nil {
		return command.PythonExecutionResponse{}, errors.New("portable python runtime is not configured")
	}

	initiatingTool := strings.TrimSpace(cmdReq.InitiatingTool)
	if initiatingTool == "" {
		initiatingTool = "command"
	}
	req := buildPortablePythonRequest(ctx, boundary, http, secrets, cmdReq.ToolCtx, initiatingTool, cmdReq.ReadOnly)
	req.Stage = portablepython.StageAttribution{
		ProgramID:        cmdReq.ProgramID,
		StageExecutionID: cmdReq.StageExecutionID,
		InterpreterFlags: append([]string(nil), cmdReq.InterpreterFlags...),
	}
	req.Mode = cmdReq.Mode
	req.Code = cmdReq.Code
	req.Script = cmdReq.Script
	if req.Mode == pythonruntime.ModeScript && strings.TrimSpace(req.Script) != "" {
		guestScript, resolveErr := resolvePythonGuestPath(cmdReq.ToolCtx, req.Script, true)
		if resolveErr != nil {
			return command.PythonExecutionResponse{}, resolveErr
		}
		req.Script = guestScript
	}
	req.Module = cmdReq.Module
	req.CLI = cmdReq.CLI
	req.CWD = cmdReq.CWD
	req.Args = cmdReq.Args
	env, err := guestEnvironment(ctx, secrets, cmdReq.ToolCtx, cmdReq.Env)
	if err != nil {
		return command.PythonExecutionResponse{}, err
	}
	req.Env = env
	req.Stdin = cmdReq.Stdin
	req.StageStreams = portablepython.StageStreams{
		Stdout: cmdReq.Stdout,
		Stderr: cmdReq.Stderr,
	}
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
		req.Roots = []pythondocuments.HostRootConfig{bindPythonRootPolicy(ctx, boundary, cmdReq.ToolCtx, initiatingTool, root)}
		req.RootSpecs = []pythondocuments.RootSpec{{
			ID:       rootID,
			Label:    rootID,
			Default:  true,
			ReadOnly: req.ReadOnly,
		}}
		req.MutationDoor = native.NewPythonMutationDoor(cmdReq.ToolCtx, req.Roots)
	}

	resp, err := executePortablePython(ctx, svc, cmdReq.ToolCtx, req)
	if err != nil {
		return command.PythonExecutionResponse{}, err
	}
	recordCommandPythonPlaces(cmdReq.ToolCtx.Effects.Out, resp)
	recordCommandPythonRuntimeFact(cmdReq.ToolCtx.Effects.Out, cmdReq, resp)
	out := commandPythonResponseFromTool(resp)
	statePythonCardFactsWithCode(cmdReq.ToolCtx.Effects.Out, resp, out.StopCode)
	return out, nil
}

func recordCommandPythonRuntimeFact(out *tools.ToolInvocationOut, cmdReq command.PythonExecutionRequest, resp *portablepython.ToolResponse) {
	if out == nil || resp == nil {
		return
	}
	stopCode := ""
	if resp.Stop != nil {
		stopCode = string(resp.Stop.Code)
	}
	cmdName := strings.TrimSpace(cmdReq.CommandName)
	if cmdName == "" {
		cmdName = strings.TrimSpace(cmdReq.CLI)
	}
	if cmdName == "" {
		cmdName = "python"
	}
	initiatingTool := strings.TrimSpace(cmdReq.InitiatingTool)
	if initiatingTool == "" {
		initiatingTool = "command"
	}
	runtimeSource := strings.TrimSpace(cmdReq.RuntimeSource)
	if runtimeSource == "" {
		runtimeSource = "bundled_guest"
	}
	fact := guidance.PythonStageRuntimeFact{
		Command:            cmdName,
		InitiatingTool:     initiatingTool,
		ProgramID:          cmdReq.ProgramID,
		StageExecutionID:   cmdReq.StageExecutionID,
		RequestedSelection: strings.TrimSpace(cmdReq.RequestedSelection),
		RuntimeKind:        "bundled",
		RuntimeSource:      runtimeSource,
		Backend:            string(resp.Backend),
		EngineTag:          resp.EngineTag,
		RuntimeImageID:     resp.RuntimeImageID,
		ExecutionID:        resp.ExecutionID,
		ReceiptID:          resp.ReceiptID,
		ExitCode:           resp.ExitCode,
		CleanCompletion:    resp.CleanCompletion,
		StopCode:           stopCode,
	}
	out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithPythonStageRuntimes(fact)
	})
}

func commandPythonEffectCertainty(resp *portablepython.ToolResponse) toolcontract.EffectCertainty {
	if resp == nil {
		return toolcontract.NoEffect
	}
	certainty := toolcontract.NoEffect
	if resp.Settlement != nil {
		if resp.Settlement.PartialFailure != nil || resp.Settlement.PartialFailureError != "" {
			return toolcontract.EffectUnknown
		}
		if len(resp.Settlement.Published) > 0 {
			certainty = toolcontract.EffectCompleted
		}
	}
	if resp.AdmissionEvidence != nil {
		for _, request := range resp.AdmissionEvidence.HTTPRecords() {
			if request.PartialFailure || request.Error != "" || request.Status == 0 {
				return toolcontract.EffectUnknown
			}
			certainty = toolcontract.EffectCompleted
		}
	}
	return certainty
}

func commandPythonResponseFromTool(resp *portablepython.ToolResponse) command.PythonExecutionResponse {
	certainty := commandPythonEffectCertainty(resp)
	beforeEffect := false
	if resp.Stop != nil && certainty == toolcontract.NoEffect && resp.Usage.GuestWork == 0 {
		hasAdmissions := resp.AdmissionEvidence != nil && (len(resp.AdmissionEvidence.Admissions()) > 0 || len(resp.AdmissionEvidence.HTTPRecords()) > 0)
		hasDocs := resp.DocumentEvidence != nil && (len(resp.DocumentEvidence.Reads()) > 0 || len(resp.DocumentEvidence.Publications()) > 0)
		beforeEffect = !hasAdmissions && !hasDocs
	}
	out := command.PythonExecutionResponse{
		ExitCode:             resp.ExitCode,
		Stdout:               resp.Stdout,
		Stderr:               resp.Stderr,
		StdoutTruncated:      resp.StdoutTruncated,
		StderrTruncated:      resp.StderrTruncated,
		StageStdoutUsed:      resp.StageStdoutUsed,
		StageStderrUsed:      resp.StageStderrUsed,
		StageStdoutDelivered: resp.StageStdoutDelivered,
		StageStderrDelivered: resp.StageStderrDelivered,
		StageStdoutErr:       resp.StageStdoutErr,
		StageStderrErr:       resp.StageStderrErr,
		ExecutionID:          resp.ExecutionID,
		ReceiptID:            resp.ReceiptID,
		Backend:              string(resp.Backend),
		EngineTag:            resp.EngineTag,
		RuntimeImageID:       resp.RuntimeImageID,
		EffectCertainty:      certainty,
		BeforeEffect:         beforeEffect,
	}
	if resp.Stop != nil {
		out.HTTPRequest = stoppedPythonAdmission(resp).Family == pythonruntime.EffectHTTP
		out.Port = resp.Stop.Port
		out.InvalidPreparedURL = resp.Stop.InvalidPreparedURL
		out.ControlledHeader = resp.Stop.ControlledHeader
		out.StopCode = string(resp.Stop.Code)
		out.StopMsg = resp.Stop.Reason
		out.Redirects = resp.Stop.Redirects
		out.RedirectSecretReferences = resp.Stop.RedirectSecretReferences
		out.SecretRequestPosition = resp.Stop.SecretRequestPosition
	} else if code, msg := commandPythonSettlementStop(resp); code != "" {
		out.StopCode = code
		out.StopMsg = msg
		out.BeforeEffect = false
		if resp.Settlement != nil {
			out.SettlementPublishedCount = len(resp.Settlement.Published)
		}
	}
	return out
}

func commandPythonSettlementStop(resp *portablepython.ToolResponse) (string, string) {
	if resp == nil || resp.Stop != nil {
		return "", ""
	}
	hasSettlementFailure := resp.Settlement != nil && (resp.Settlement.PartialFailure != nil ||
		strings.TrimSpace(resp.Settlement.PartialFailureError) != "" ||
		len(resp.Settlement.Conflicts) > 0)
	if !hasSettlementFailure && !(resp.ExitCode == 0 && !resp.CleanCompletion) {
		return "", ""
	}
	reason := ""
	if resp.Settlement != nil {
		reason = strings.TrimSpace(resp.Settlement.PartialFailureError)
		if len(resp.Settlement.Conflicts) > 0 {
			if reason == "" {
				reason = "staged workspace write conflicted with concurrent file modification"
			}
			return "COMMAND_REVISION_CONFLICT", reason
		}
		if resp.Settlement.PartialFailure != nil {
			if reject := toolrejection.AsToolReject(resp.Settlement.PartialFailure); reject != nil && reject.Code != "" {
				if reason == "" {
					reason = reject.Error()
				}
				return reject.Code, reason
			}
			if errors.Is(resp.Settlement.PartialFailure, fs.ErrPermission) || errors.Is(resp.Settlement.PartialFailure, pythonruntime.ErrnoEROFS) {
				if reason == "" {
					reason = resp.Settlement.PartialFailure.Error()
				}
				return "WRITE_PATH_DENIED", reason
			}
			if reason == "" {
				reason = resp.Settlement.PartialFailure.Error()
			}
			return "TOOL_OWNER_FAILED", reason
		}
	}
	if reason == "" {
		reason = "python workspace settlement did not complete cleanly"
	}
	return "TOOL_OWNER_FAILED", reason
}

func recordDirectPythonPlaces(out *tools.ToolInvocationOut, resp *portablepython.ToolResponse) {
	if out != nil && len(resp.UnresolvedPlaces) > 0 {
		out.Facts = out.Facts.WithPythonReferencePlaces(guidance.PythonReferencePlaces{ExecutionID: resp.ExecutionID, Places: resp.UnresolvedPlaces})
	}
}

func recordCommandPythonPlaces(out *tools.ToolInvocationOut, resp *portablepython.ToolResponse) {
	if out == nil || len(resp.UnresolvedPlaces) == 0 {
		return
	}

	obs := guidance.PythonReferencePlaces{ExecutionID: resp.ExecutionID}
	for _, p := range resp.UnresolvedPlaces {
		if p.Kind == "file" {
			obs.Places = append(obs.Places, p)
		}
	}
	for _, stream := range []string{resp.Stdout, resp.Stderr} {
		for _, span := range secretmatch.ReferenceTokenIndexes(stream) {
			if obs.StreamReferences == nil {
				obs.StreamReferences = map[string]struct{}{}
			}
			obs.StreamReferences[stream[span[0]:span[1]]] = struct{}{}
		}
	}
	out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithPythonReferencePlaces(obs)
	})
}

func executePortablePython(ctx context.Context, svc *portablepython.Service, tc tools.ToolContext, req portablepython.ToolRequest) (*portablepython.ToolResponse, error) {
	ctx = secretmatch.WithAskAttribution(ctx, secretmatch.AskAttribution{SessionID: tc.Identity.SessionID, RootSessionID: tc.ChatSessionID(), ProjectID: tc.Identity.ProjectID, ToolCallID: tc.Identity.ToolCallID})
	return svc.ExecuteTool(ctx, req)
}

func (p *PortablePythonRunner) snapshot() (*portablepython.Service, *sandbox.Boundary, pythonhttp.HTTPAuthority, *toolexecution.Secrets) {
	if p == nil {
		return nil, nil, pythonhttp.HTTPAuthority{}, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.service, p.boundary, p.http, p.secrets
}

// buildPortablePythonRequest is the single common trusted invocation builder
// shared by direct `python` and managed `command` Portable Python entries.
func buildPortablePythonRequest(
	ctx context.Context,
	boundary *sandbox.Boundary,
	http pythonhttp.HTTPAuthority,
	secrets *toolexecution.Secrets,
	tc tools.ToolContext,
	initiatingTool string,
	readOnly bool,
) portablepython.ToolRequest {
	ctx = sandbox.WithSessionID(ctx, tc.Identity.SessionID)
	allowedEffects := resolvePythonAllowedEffects(ctx, boundary, tc)
	source := toolcontract.PythonSource{
		Worker: tc.Identity.WorkerJobID != "", OnBranch: tc.Source.WorkerBranchRoot != "", ReadOnly: readOnly || tc.Source.ReadOnly,
	}
	session := toolcontract.NewPythonSession(tc.Identity.ProjectID, tc.Source.AskMode, source)
	authority := session.RequestAuthority(true, toolcontract.PythonServices{Runtime: true, Resolver: secrets.ResolverAvailable()}, allowedEffects)
	readOnly = authority.ReadOnly
	if readOnly {
		allowedEffects = 0
	}
	runnerEffects := &pythonadmission.AllowedEffects{
		AllowMutation:      allowedEffects.Allows(pyEffectMutation),
		AllowNetworkEgress: allowedEffects.Allows(pyEffectNetwork),
		AllowExternalExec:  allowedEffects.Allows(pyEffectExternalExec),
	}
	roots, rootSpecs := buildPythonRoots(ctx, boundary, tc, initiatingTool, readOnly)

	var mutationDoor pythondocuments.MutationDoor
	if len(roots) > 0 {
		mutationDoor = native.NewPythonMutationDoor(tc, roots)
	}
	editorBridge := newEditorDocumentsBridge(tc)

	http.Tool = tc
	return portablepython.ToolRequest{
		ManagedRequestHelp: authority.ResolvesSecrets,
		HTTP:               http,
		CallID:             tc.Identity.ToolCallID,
		SessionID:          tc.Identity.SessionID,
		Actor:              tc.Identity.Agent,
		View:               string(tc.Source.SourceWorkspaceKind),
		Surface:            tc.Turn.TurnSurfaceID,
		InitiatingTool:     initiatingTool,
		ReadOnly:           readOnly,
		AllowedEffects:     runnerEffects,
		Policy:             buildPythonSessionPolicy(tc, readOnly),
		Roots:              roots,
		RootSpecs:          rootSpecs,
		Editor:             editorBridge,
		MutationDoor:       mutationDoor,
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
// surfacecatalog.RestrictCommandEffects). The shared request policy applies
// the invocation workspace and root mode to these effects.
func resolvePythonAllowedEffects(ctx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext) toolcontract.CommandEffects {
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

	if !hasProfileOrSurface {
		return pyEffectMutation
	}
	return allowed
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
	pythonRunner **PortablePythonRunner,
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
	pyHandler := NewPortablePythonRunner(pythonSvc, boundary, nil, pythonhttp.HTTPAuthority{})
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
	*commandStopTool = &command.CommandStopTool{
		StopPythonPreview: func(ctx context.Context, sessionID, handle string) error {
			svc, _, _, _ := pyHandler.snapshot()
			if svc == nil {
				return fmt.Errorf("%w: portable python service is not configured", pythonadmission.ErrPreviewJobNotFound)
			}
			return svc.StopPreviewJobForSession(ctx, sessionID, handle)
		},
	}
	if err := reg.Register("command", (*commandTool).Run); err != nil {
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
