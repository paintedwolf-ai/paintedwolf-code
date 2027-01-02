package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/pythonadmission"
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
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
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
	// programs records where the files came from that a direct call writes.
	programs *command.ProgramRuntime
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

	req, layout := buildPortablePythonRequest(ctx, boundary, http, secrets, tc, "python", false)
	req.ExecutionID = pythonExecutionID(tc.Identity)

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
	tracked, finishSources, err := p.programs.TrackSources(evidence.WithProgramReads(ctx), "python", tc)
	if err != nil {
		return "", err
	}
	resp, err := executePortablePython(tracked, svc, tc, req)
	if err := errors.Join(err, finishSources()); err != nil {
		return "", err
	}
	recordPythonSourceDeliveries(tracked, tc, p.programs, req.Roots, req.RootSpecs, resp)
	recordDirectPythonPlaces(tc.Effects.Out, resp)
	recordPythonOutsidePaths(tc.Effects.Out, resp, pythonUsableFolderVars(layout))
	recordUnlistedValues(tc.Effects.Out, resp.UnlistedValues)
	terminalReject := pythonTerminalRejectionForTurn(resp, tc, boundary)
	stopCode := ""
	if terminalReject != nil {
		stopCode = terminalReject.Code.String()
	}
	statePythonCardFactsWithCode(tc.Effects.Out, resp, stopCode)
	encoded, err := json.Marshal(resp)
	if err != nil {
		return "", err
	}
	if tc.Effects.ReportTerminalStop != nil && terminalReject != nil {
		p.programs.RecordShownSource(context.WithoutCancel(ctx), tc, terminalReject)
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

	protected := newPythonProtectedPaths(cmdReq.ToolCtx)
	req, layout := portablePythonRequest(ctx, boundary, http, secrets, cmdReq.ToolCtx, "command", cmdReq.ReadOnly, protected)
	req.ExecutionID = cmdReq.ExecutionID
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
	env, err := guestEnvironment(ctx, secrets, cmdReq.ToolCtx, cmdReq.Env)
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
		req.Roots = []pythondocuments.HostRootConfig{bindPythonRootPolicy(ctx, boundary, cmdReq.ToolCtx, root, protected)}
		req.RootSpecs = []pythondocuments.RootSpec{{
			ID:          rootID,
			Label:       rootID,
			GuestPath:   filepath.ToSlash(cleanPath),
			PhysicalDir: filepath.ToSlash(cleanPath),
			Default:     true,
			ReadOnly:    req.ReadOnly,
		}}
		req.MutationDoor = native.NewPythonMutationDoor(cmdReq.ToolCtx, req.Roots)
	}

	resp, err := executePortablePython(ctx, svc, cmdReq.ToolCtx, req)
	if err != nil {
		return command.PythonExecutionResponse{}, err
	}
	recordCommandPythonPlaces(cmdReq.ToolCtx.Effects.Out, resp)
	recordPythonOutsidePaths(cmdReq.ToolCtx.Effects.Out, resp, pythonUsableFolderVars(layout))
	recordUnlistedValues(cmdReq.ToolCtx.Effects.Out, resp.UnlistedValues)
	out := command.PythonExecutionResponse{
		ExitCode:  resp.ExitCode,
		Stdout:    resp.Stdout,
		Stderr:    resp.Stderr,
		Untrusted: resp.Untrusted,
	}
	if resp.DatabaseEffects.CopyRefused != nil {
		out.CopyRelations = resp.DatabaseEffects.CopyRefused.Relations
		out.CopyTarget = resp.DatabaseEffects.CopyRefused.Target
	}
	out.CompletedEffects, out.UncertainEffects = pythonEffects(resp)
	if resp.Stop == nil {
		out.FileRefusal = refusedPythonFileChange(resp, toolcontract.ToolCommand)
	} else {
		out.HTTPRequest = stoppedPythonAdmission(resp).Family == pythonruntime.EffectHTTP
		out.Port = resp.Stop.Port
		out.InvalidPreparedURL = resp.Stop.InvalidPreparedURL
		out.ControlledHeader = resp.Stop.ControlledHeader
		out.StopCode = resp.Stop.Code
		out.StopMsg = resp.Stop.Reason
		out.ReadRefused = resp.ReadRefused
		out.Redirects = resp.Stop.Redirects
		out.RedirectSecretReferences = resp.Stop.RedirectSecretReferences
		out.SecretRequestPosition = resp.Stop.SecretRequestPosition
	}
	return out, nil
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
	resp, err := svc.ExecuteTool(ctx, req)
	if resp != nil && tc.Effects.Out != nil {
		for _, name := range (programChanges{databases: resp.Databases}).savedDatabases() {
			tc.Effects.Out.RecordChangedDatabase(name)
		}
	}
	return resp, err
}

func (p *portablePythonRunner) snapshot() (*portablepython.Service, *sandbox.Boundary, pythonhttp.HTTPAuthority, *toolexecution.Secrets) {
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
) (portablepython.ToolRequest, projectpaths.PythonLayout) {
	return portablePythonRequest(ctx, boundary, http, secrets, tc, initiatingTool, readOnly, newPythonProtectedPaths(tc))
}

func portablePythonRequest(
	ctx context.Context,
	boundary *sandbox.Boundary,
	http pythonhttp.HTTPAuthority,
	secrets *toolexecution.Secrets,
	tc tools.ToolContext,
	initiatingTool string,
	readOnly bool,
	protected *pythonProtectedPaths,
) (portablepython.ToolRequest, projectpaths.PythonLayout) {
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
	layout := projectpaths.BuildPythonLayout(tc, readOnly)
	roots, rootSpecs := buildPythonRoots(ctx, boundary, tc, layout, protected)

	door := native.NewPythonMutationDoor(tc, roots)
	editor := NewEditorDocumentsBridge(ctx, tc, roots)
	editorBridge, _ := editor.(*editorDocumentsBridge)
	if editorBridge != nil {
		editorBridge.taken = door.Taken()
	}

	var workspaceHelp func(context.Context, string, string, bool) (string, error)
	if f := tc.Host.Databases; f != nil {
		workspaceHelp = func(ctx context.Context, namespace, basename string, writable bool) (string, error) {
			entry, err := f.Lookup(basename)
			if err != nil || entry.Records() || f.Authorize(ctx, entry.Key) != nil {
				return "", ctx.Err()
			}
			return renderWorkspaceHelp(ctx, namespace, basename, writable)
		}
	}
	http.Tool = tc
	return portablepython.ToolRequest{
		Databases:          portablepython.DatabaseAccess{Open: pythonDatabases(ctx, boundary, tc, roots, initiatingTool, !readOnly && runnerEffects.AllowMutation), Help: workspaceHelp},
		Settlement:         pythonSettlement(tc, door, editorBridge, protected),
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
		Policy:             buildPythonSessionPolicy(tc, readOnly, unresolvedProfile),
		ReadRules:          newPythonReadRules(ctx, tc, protected, roots),
		FileAsks:           tc.Files.FileAsks,
		Roots:              roots,
		RootSpecs:          rootSpecs,
		TempLayout: portablepython.TempLayoutConfig{
			BlockedPaths:    layout.BlockedPaths,
			SharedTempDir:   layout.SharedTempDir,
			AllowSharedTemp: !readOnly && runnerEffects.AllowMutation && layout.SharedTempDir != "",
		},
		Editor:       editor,
		MutationDoor: door,
	}, layout
}

// pythonExecutionID identifies one call of the direct tool for as long as its settlement is kept.
// Providers reuse call IDs in other sessions, so the session is part of it.
func pythonExecutionID(id tools.InvocationIdentity) string {
	call := strings.TrimSpace(id.ToolCallID)
	if call == "" {
		return ""
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(id.SessionID+"\x00"+call)).String()
}

func renderWorkspaceHelp(ctx context.Context, namespace, basename string, writable bool) (string, error) {
	return guidance.RenderGuidanceWithReach(ctx, toolreach.FromContext(ctx), "enrich/workspace-python", prompts.WorkspacePythonFacts(namespace, basename, writable))
}

func buildPythonSessionPolicy(tc tools.ToolContext, readOnly, unresolvedProfile bool) pythonadmission.PolicyEvaluator {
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

		case pythonruntime.EffectFilesystemMetadata, pythonruntime.EffectFilesystemRead, pythonruntime.EffectFilesystemWrite:
			if unresolvedProfile && op.Target.Namespace == pythonruntime.NamespaceWorkspace {
				return pythonadmission.PolicyDecision{
					Kind:      pythonruntime.DecisionStop,
					Condition: pythonadmission.ConditionEffectDenied,
					Reason:    fmt.Sprintf("workspace operation blocked: unresolved profile %q", tc.ProfileID()),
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
	checkObserver **native.CheckObserver,
	pythonRunner **portablePythonRunner,
) error {
	ft := command.NewCommandFailureTracker()
	pyHandler := &portablePythonRunner{service: pythonSvc, boundary: boundary}
	if pythonRunner != nil {
		*pythonRunner = pyHandler
	}
	programs := &command.ProgramRuntime{
		Registry:       reg,
		Boundary:       boundary,
		Supervisor:     &command.ProgramSupervisor{},
		Evaluate:       commandprogram.Evaluate,
		Ports:          hostprocess.New(),
		FailureTracker: ft,
		PortablePython: pyHandler,
		SavesDuring:    sourceview.ReportSavesDuring,
	}
	pyHandler.programs = programs
	*commandTool = &command.CommandTool{Runner: runner, Boundary: boundary, FailureTracker: ft, Programs: programs}
	*checkObserver = &native.CheckObserver{Inputs: native.ExecutionRevisions{Boundary: boundary}}
	programs.CheckObserver = *checkObserver
	if err := reg.Register("command", (*commandTool).Run); err != nil {
		return err
	}
	return reg.Register("python", pyHandler.Run)
}
