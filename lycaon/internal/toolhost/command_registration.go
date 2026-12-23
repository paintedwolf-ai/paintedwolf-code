package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// portablePythonRunner holds an optional live portablepython.Service for the
// direct `python` tool handler.
type portablePythonRunner struct {
	mu       sync.RWMutex
	service  *portablepython.Service
	boundary *sandbox.Boundary
	http     pythonhttp.HTTPAuthority
	secrets  *toolexecution.Secrets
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
	validated, err := projectpaths.ValidatePythonToolArgs(args)
	if err != nil {
		return "", err
	}
	svc, boundary, http, secrets := p.snapshot()
	if svc == nil {
		return "", errors.New("portable python runtime is not configured")
	}

	req, layout, ruleRejection := buildPortablePythonRequest(ctx, boundary, http, secrets, tc, "python", false)

	resolvedArgs := make(map[string]any, len(args))
	for k, v := range args {
		resolvedArgs[k] = v
	}

	priorBound, _ := tc.Host.BoundPython.(*projectpaths.PythonBoundInvocation)
	var boundCwd projectpaths.PythonBoundTarget
	needsCWD := projectpaths.PythonRequiresCWDBinding(validated)
	if (priorBound != nil && priorBound.HasCWD) || needsCWD {
		if priorBound != nil {
			if !priorBound.HasCWD || priorBound.CWD.Submitted != validated.Cwd {
				return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
					"reason": "cwd changed between approval and execution",
					"tool":   "python",
				})
			}
			if err := projectpaths.RevalidatePythonBoundTarget(ctx, tc, layout, priorBound.CWD); err != nil {
				return "", err
			}
			boundCwd = priorBound.CWD
		} else {
			boundCwd, err = projectpaths.BindPythonCWD(ctx, tc, layout, validated.Cwd)
			if err != nil {
				return "", err
			}
		}
		resolvedArgs["cwd"] = boundCwd.GuestPath
	}
	if validated.Script != "" {
		var boundScript projectpaths.PythonBoundTarget
		if priorBound != nil {
			if !priorBound.HasScript || priorBound.Script.Submitted != validated.Script {
				return "", toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
					"reason": "script changed between approval and execution",
					"tool":   "python",
				})
			}
			if err := projectpaths.RevalidatePythonBoundTarget(ctx, tc, layout, priorBound.Script); err != nil {
				return "", err
			}
			boundScript = priorBound.Script
		} else {
			boundScript, err = projectpaths.BindPythonScript(ctx, tc, layout, boundCwd, validated.Script)
			if err != nil {
				return "", err
			}
		}
		req.SubmittedScript = validated.Script
		resolvedArgs["script"] = boundScript.GuestPath
	}

	req.RawArgs = resolvedArgs

	env, err := guestEnvironment(ctx, secrets, tc, layout.FolderEnv())
	if err != nil {
		return "", err
	}
	req.Env = env
	resp, err := executePortablePython(ctx, svc, tc, req)
	if err != nil {
		return "", err
	}
	recordDirectPythonPlaces(tc.Effects.Out, resp)
	recordPythonOutsidePaths(tc.Effects.Out, resp, pythonUsableFolderVars(layout))
	recordPythonSourceNavAreaReads(ctx, tc, resp)
	var terminalReject *toolrejection.ToolReject
	stopCode := ""
	if resp.Stop != nil {
		terminalReject = pythonTerminalRejectionForTurn(resp, tc)
		if ruleReject := ruleRejection.get(); ruleReject != nil {
			terminalReject = mergePythonRuleRejection(terminalReject, ruleReject)
		}
		stopCode = terminalReject.Code.String()
	} else if resp.Settlement != nil {
		if settleReject := toolrejection.AsToolReject(resp.Settlement.PartialFailure); settleReject != nil {
			terminalReject = mergePythonRuleRejection(&toolrejection.ToolReject{
				Code: settleReject.Code,
				Data: map[string]any{
					"tool":                    "python",
					"python_guest":            true,
					"execution_id":            resp.ExecutionID,
					"prior_completed_effects": len(resp.Settlement.Published),
				},
			}, settleReject)
			stopCode = terminalReject.Code.String()
		}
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
	case resp.Stop != nil && resp.Stop.Code == policycode.PythonCancelled:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeInterrupted})
	case resp.Stop != nil:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeFailed})
		code := strings.TrimSpace(overrideStopCode)
		if code == "" {
			code = resp.Stop.Code.String()
		}
		if code != "" {
			out.StateCardFact(api.ActionFact{Kind: api.ActionFactStoppedBy, By: "host_stop", Code: code})
		}
	case resp.PreviewRecord != nil:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeCompleted})
	case resp.ExitCode == 0 && !resp.CleanCompletion:
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeFailed})
	case resp.ExitCode == 0:
		code := 0
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomePassed, ExitCode: &code})
	default:
		code := resp.ExitCode
		out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: api.ActionResultOutcomeFailed, ExitCode: &code})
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
	svc, boundary, http, secrets := p.snapshot()
	if svc == nil {
		return command.PythonExecutionResponse{}, errors.New("portable python runtime is not configured")
	}

	req, layout, ruleRejection := buildPortablePythonRequest(ctx, boundary, http, secrets, cmdReq.ToolCtx, "command", cmdReq.ReadOnly)
	req.Mode = cmdReq.Mode
	req.Code = cmdReq.Code
	req.Script = cmdReq.Script
	req.Module = cmdReq.Module
	req.CLI = cmdReq.CLI
	req.CWD = cmdReq.CWD
	if req.CWD != "" && !strings.HasPrefix(req.CWD, "/") && layout.DefaultEntry != nil {
		req.CWD = filepath.ToSlash(filepath.Join(filepath.FromSlash(layout.DefaultEntry.LogicalDir), req.CWD))
	}
	req.Args = cmdReq.Args
	// The shell decides what its programs inherit. Folder variables are shell
	// variables, so they reach the guest only when the source exports them.
	exportedEnv := maps.Clone(cmdReq.Env)
	if layout.SessionOutputDir == "" {
		// This launch withholds the folder, so an export of it names nothing.
		delete(exportedEnv, projectroot.VirtualOutputLabel)
	}
	env, err := guestEnvironment(ctx, secrets, cmdReq.ToolCtx, exportedEnv)
	if err != nil {
		return command.PythonExecutionResponse{}, err
	}
	req.Env = env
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
		cleanPath := filepath.Clean(cmdReq.RootPath)
		root := pythondocuments.HostRootConfig{ID: rootID, Dir: cleanPath, ReadOnly: req.ReadOnly}
		req.Roots = []pythondocuments.HostRootConfig{bindPythonRootPolicy(ctx, boundary, cmdReq.ToolCtx, root)}
		req.RootSpecs = []pythondocuments.RootSpec{{
			ID:          rootID,
			Label:       rootID,
			GuestPath:   filepath.ToSlash(cleanPath),
			PhysicalDir: filepath.ToSlash(cleanPath),
			Default:     true,
			ReadOnly:    req.ReadOnly,
		}}
		req.MutationDoor = native.NewPythonMutationDoor(cmdReq.ToolCtx, req.Roots).WithOperation("command")
	}

	resp, err := executePortablePython(ctx, svc, cmdReq.ToolCtx, req)
	if err != nil {
		return command.PythonExecutionResponse{}, err
	}
	recordCommandPythonPlaces(cmdReq.ToolCtx.Effects.Out, resp)
	recordPythonOutsidePaths(cmdReq.ToolCtx.Effects.Out, resp, pythonUsableFolderVars(layout))
	out := command.PythonExecutionResponse{
		ExitCode: resp.ExitCode,
		Stdout:   resp.Stdout,
		Stderr:   resp.Stderr,
	}
	if resp.Stop != nil {
		out.HTTPRequest = stoppedPythonAdmission(resp).Family == pythonruntime.EffectHTTP
		out.Port = resp.Stop.Port
		out.InvalidPreparedURL = resp.Stop.InvalidPreparedURL
		out.ControlledHeader = resp.Stop.ControlledHeader
		out.StopCode = resp.Stop.Code
		out.StopMsg = resp.Stop.Reason
		out.Redirects = resp.Stop.Redirects
		out.RedirectSecretReferences = resp.Stop.RedirectSecretReferences
		out.SecretRequestPosition = resp.Stop.SecretRequestPosition
		if resp.Settlement != nil {
			if resp.Stop.Code == policycode.CommandRevisionConflict && len(resp.Settlement.Conflicts) > 0 {
				conflict := resp.Settlement.Conflicts[0]
				out.StopReject = &toolrejection.ToolReject{
					Code: policycode.CommandRevisionConflict,
					Data: map[string]any{
						"tool":                     "command",
						"python_guest":             true,
						"stopped_operation":        "workspace publication",
						"path":                     conflict.Target.RelPath,
						"expected_revision":        conflict.ExpectedRevision,
						"observed_revision":        conflict.ActualRevision,
						"revision_change_observed": true,
						"prior_completed_effects":  len(resp.Settlement.Published),
					},
				}
			} else if reject := toolrejection.AsToolReject(resp.Settlement.PartialFailure); reject != nil && reject.Code == resp.Stop.Code {
				out.StopReject = cloneSettlementRejectForCommand(resp, reject)
			}
		}
		if out.StopReject == nil {
			if ruleReject := ruleRejection.get(); ruleReject != nil {
				out.StopReject = cloneSettlementRejectForCommand(resp, ruleReject)
				out.StopCode = out.StopReject.Code
			}
		}
	} else if resp.Settlement != nil {
		if reject := toolrejection.AsToolReject(resp.Settlement.PartialFailure); reject != nil {
			out.StopReject = cloneSettlementRejectForCommand(resp, reject)
			out.StopCode = out.StopReject.Code
		}
	}
	return out, nil
}

func cloneSettlementRejectForCommand(resp *portablepython.ToolResponse, reject *toolrejection.ToolReject) *toolrejection.ToolReject {
	cloned := *reject
	data := make(map[string]any, len(reject.Data)+3)
	for k, v := range reject.Data {
		data[k] = v
	}
	data["python_guest"] = true
	data["stopped_operation"] = "workspace publication"
	if resp != nil && resp.Settlement != nil {
		data["prior_completed_effects"] = len(resp.Settlement.Published)
	}
	cloned.Data = data
	return &cloned
}

func recordDirectPythonPlaces(out *tools.ToolInvocationOut, resp *portablepython.ToolResponse) {
	if out != nil && len(resp.UnresolvedPlaces) > 0 {
		out.Facts = out.Facts.WithPythonReferencePlaces(guidance.PythonReferencePlaces{ExecutionID: resp.ExecutionID, Places: resp.UnresolvedPlaces})
	}
}

func recordPythonOutsidePaths(out *tools.ToolInvocationOut, resp *portablepython.ToolResponse, folderVars []string) {
	if out == nil || resp == nil || resp.OutsidePaths.Empty() {
		return
	}
	out.WithLock(func(o *tools.ToolInvocationOut) {
		o.Facts = o.Facts.WithPythonOutsidePaths(&guidance.PythonOutsidePaths{
			Summary:    resp.OutsidePaths,
			FolderVars: folderVars,
		})
	})
}

func recordCommandPythonPlaces(out *tools.ToolInvocationOut, resp *portablepython.ToolResponse) {
	if out == nil || len(resp.UnresolvedPlaces) == 0 {
		return
	}

	obs := guidance.PythonReferencePlaces{ExecutionID: resp.ExecutionID}
	for _, p := range resp.UnresolvedPlaces {
		if p.Kind == pythonruntime.ReferencePlaceFile {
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
	out.Facts = out.Facts.WithPythonReferencePlaces(obs)
}

func executePortablePython(ctx context.Context, svc *portablepython.Service, tc tools.ToolContext, req portablepython.ToolRequest) (*portablepython.ToolResponse, error) {
	ctx = secretmatch.WithAskAttribution(ctx, secretmatch.AskAttribution{SessionID: tc.Identity.SessionID, RootSessionID: tc.ChatSessionID(), ProjectID: tc.Identity.ProjectID, ToolCallID: tc.Identity.ToolCallID})
	return svc.ExecuteTool(ctx, req)
}

func (p *portablePythonRunner) snapshot() (*portablepython.Service, *sandbox.Boundary, pythonhttp.HTTPAuthority, *toolexecution.Secrets) {
	if p == nil {
		return nil, nil, pythonhttp.HTTPAuthority{}, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.service, p.boundary, p.http, p.secrets
}

type pythonRuleRejection struct {
	mu     sync.Mutex
	reject *toolrejection.ToolReject
}

func (r *pythonRuleRejection) record(err error) {
	if r == nil || err == nil {
		return
	}
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		reject = &toolrejection.ToolReject{
			Code: policycode.CommandEffectNotAllowed,
			Data: map[string]any{"reason": err.Error()},
		}
	}
	r.mu.Lock()
	if r.reject == nil {
		copied := *reject
		r.reject = &copied
	}
	r.mu.Unlock()
}

func (r *pythonRuleRejection) get() *toolrejection.ToolReject {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reject == nil {
		return nil
	}
	copied := *r.reject
	return &copied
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
) (portablepython.ToolRequest, projectpaths.PythonLayout, *pythonRuleRejection) {
	ctx = sandbox.WithSessionID(ctx, tc.Identity.SessionID)
	allowedEffects, unresolvedProfile := resolvePythonAllowedEffects(ctx, boundary, tc)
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
	outputReject := preparePythonOutputDir(ctx, tc)
	layout := projectpaths.BuildPythonLayout(tc, readOnly)
	roots, rootSpecs := buildPythonRoots(ctx, boundary, tc, layout, outputReject)

	var mutationDoor pythondocuments.MutationDoor
	if len(roots) > 0 {
		mutationDoor = native.NewPythonMutationDoor(tc, roots).WithOperation(initiatingTool)
	}
	editorBridge := newEditorDocumentsBridgeForOperation(tc, initiatingTool)
	ruleRejection := &pythonRuleRejection{}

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
		Policy:             buildPythonSessionPolicy(tc, initiatingTool, readOnly, unresolvedProfile, outputReject, ruleRejection),
		Roots:              roots,
		RootSpecs:          rootSpecs,
		TempLayout: portablepython.TempLayoutConfig{
			BlockedPaths:    layout.BlockedPaths,
			SharedTempDir:   layout.SharedTempDir,
			AllowSharedTemp: !readOnly && runnerEffects.AllowMutation && layout.SharedTempDir != "",
		},
		Editor:       editorBridge,
		MutationDoor: mutationDoor,
	}, layout, ruleRejection
}

// preparePythonOutputDir brings the session's output files up to date. When it
// cannot, the folder stays in the guest's view and every access to it is
// refused with the returned reason, as other tools refuse it.
func preparePythonOutputDir(ctx context.Context, tc tools.ToolContext) *toolrejection.ToolReject {
	if strings.TrimSpace(tc.Host.SessionOutputDir) == "" || tc.Host.SessionOutputViews == nil {
		return nil
	}
	err := tc.Host.SessionOutputViews.EnsureSessionViews(ctx, tc.Identity.SessionID, tc.Host.SessionOutputDir)
	if err == nil {
		return nil
	}
	slog.WarnContext(ctx, "session output is unavailable to Python", "session_id", tc.Identity.SessionID, "error", err)
	return &toolrejection.ToolReject{
		Code: policycode.SessionOutputUnavailable,
		Data: map[string]any{"path": "$" + projectroot.VirtualOutputLabel},
	}
}

func buildPythonSessionPolicy(tc tools.ToolContext, initiatingTool string, readOnly, unresolvedProfile bool, outputReject *toolrejection.ToolReject, ruleReject *pythonRuleRejection) pythonadmission.PolicyEvaluator {
	return func(ctx context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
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

		case pythonruntime.EffectFilesystemMetadata, pythonruntime.EffectFilesystemRead, pythonruntime.EffectFilesystemWrite:
			if outputReject != nil && op.Target.RootID == projectroot.VirtualOutputLabel {
				ruleReject.record(outputReject)
				return pythonadmission.PolicyDecision{
					Kind:      pythonruntime.DecisionStop,
					Condition: pythonadmission.ConditionEffectDenied,
					Reason:    tools.ErrSessionOutputUnavailable.Error(),
				}
			}
			if unresolvedProfile && op.Target.Namespace == pythonruntime.NamespaceWorkspace {
				return pythonadmission.PolicyDecision{
					Kind:      pythonruntime.DecisionStop,
					Condition: pythonadmission.ConditionEffectDenied,
					Reason:    fmt.Sprintf("workspace operation blocked: unresolved profile %q", tc.ProfileID()),
				}
			}
			if op.Family == pythonruntime.EffectFilesystemWrite && op.Target.Namespace == pythonruntime.NamespaceWorkspace && tc.Effects.EvaluateEffectRules != nil {
				effect := toolcontract.ReachedEffect{
					InitiatingTool: initiatingTool,
					TargetPath:     op.Target.RelPath,
					Effects:        pyEffectMutation,
				}
				if err := tc.Effects.EvaluateEffectRules(ctx, effect); err != nil {
					ruleReject.record(err)
					return pythonadmission.PolicyDecision{
						Kind:      pythonruntime.DecisionStop,
						Condition: pythonadmission.ConditionEffectDenied,
						Reason:    err.Error(),
					}
				}
			}
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}

		case pythonruntime.EffectImport,
			pythonruntime.EffectHTTP,
			pythonruntime.EffectHostWork:
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}

		default:
			return pythonadmission.PolicyDecision{
				Kind:      pythonruntime.DecisionStop,
				Condition: pythonadmission.ConditionEffectDenied,
				Reason:    fmt.Sprintf("unknown python effect family %q stopped by default session policy", op.Family),
			}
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
func resolvePythonAllowedEffects(ctx context.Context, boundary *sandbox.Boundary, tc tools.ToolContext) (toolcontract.CommandEffects, bool) {
	hasProfile := boundary != nil
	hasSurface := tc.Turn.TurnSurfaceID != ""
	hasProfileOrSurface := hasProfile || hasSurface
	var allowed toolcontract.CommandEffects
	unresolvedProfile := false
	if hasProfile {
		if profileEffects, err := boundary.CommandEffects(ctx, tc.ProfileID()); err == nil {
			allowed = profileEffects
		} else {
			// Fail closed: an unresolved required profile MUST NEVER widen
			// effective permissions to pyEffectAll even when a surface is present.
			allowed = pyEffectReadOnly
			unresolvedProfile = true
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
		return pyEffectMutation, false
	}
	return allowed, unresolvedProfile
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
