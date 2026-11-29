package toolhost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/hostenv"
)

// portablePythonRunner holds an optional live portablepython.Service for the
// direct `python` tool handler.
type portablePythonRunner struct {
	mu        sync.RWMutex
	service   *portablepython.Service
	boundary  *sandbox.Boundary
	approvals *settings.ApprovalStore
}

func (p *portablePythonRunner) SetService(svc *portablepython.Service) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.service = svc
	p.mu.Unlock()
}

func (p *portablePythonRunner) SetApprovals(store *settings.ApprovalStore) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.approvals = store
	p.mu.Unlock()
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
		return "", err
	}
	svc, boundary, approvals := p.snapshot()
	if svc == nil {
		return "", errors.New("portable python runtime is not configured")
	}

	req := buildPortablePythonRequest(ctx, boundary, approvals, svc.Broker(), tc, "python", false)
	req.RawArgs = args
	resp, err := svc.ExecuteTool(ctx, req)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(resp)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// ExecuteCommand implements command.PythonRunner through the exact same
// trusted invocation builder as direct `python`, preserving the actual surface,
// session/call identity, profile command_effects, live editor bridge, host
// mutation door, and egress/approval policy while recording "command" as the
// initiating tool separately from Surface.
func (p *portablePythonRunner) ExecuteCommand(ctx context.Context, cmdReq command.PythonExecutionRequest) (command.PythonExecutionResponse, error) {
	svc, boundary, approvals := p.snapshot()
	if svc == nil {
		return command.PythonExecutionResponse{}, errors.New("portable python runtime is not configured")
	}

	req := buildPortablePythonRequest(ctx, boundary, approvals, svc.Broker(), cmdReq.ToolCtx, "command", cmdReq.ReadOnly)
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
		req.Roots = []pythondocuments.HostRootConfig{{
			ID:       rootID,
			Dir:      cmdReq.RootPath,
			ReadOnly: req.ReadOnly,
		}}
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
		out.StopCode = string(resp.Stop.Code)
		out.StopMsg = resp.Stop.Reason
	}
	return out, nil
}

func (p *portablePythonRunner) snapshot() (*portablepython.Service, *sandbox.Boundary, *settings.ApprovalStore) {
	if p == nil {
		return nil, nil, nil
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.service, p.boundary, p.approvals
}

// buildPortablePythonRequest is the single common trusted invocation builder
// shared by direct `python` and managed `command` Portable Python entries.
func buildPortablePythonRequest(
	ctx context.Context,
	boundary *sandbox.Boundary,
	approvals *settings.ApprovalStore,
	broker *pythonadmission.ApprovalBroker,
	tc tools.ToolContext,
	initiatingTool string,
	readOnly bool,
) portablepython.ToolRequest {
	allowedEffects := resolvePythonAllowedEffects(ctx, boundary, tc)
	readOnly = readOnly || tc.Source.ReadOnly || tc.Source.AskMode || !allowedEffects.AllowMutation
	if tc.Identity.WorkerJobID != "" && tc.Source.WorkerBranchRoot == "" {
		readOnly = true
	}
	if readOnly {
		allowedEffects.AllowMutation = false
	}
	roots, rootSpecs := buildPythonRoots(tc, readOnly)

	var mutationDoor pythondocuments.MutationDoor
	if len(roots) > 0 {
		mutationDoor = native.NewPythonMutationDoor(tc, roots)
	}
	editorBridge := newEditorDocumentsBridge(tc)

	return portablepython.ToolRequest{
		CallID:         tc.Identity.ToolCallID,
		SessionID:      tc.Identity.SessionID,
		Actor:          tc.Identity.Agent,
		View:           string(tc.Source.SourceWorkspaceKind),
		Surface:        tc.Turn.TurnSurfaceID,
		InitiatingTool: initiatingTool,
		ReadOnly:       readOnly,
		AllowedEffects: allowedEffects,
		Policy:         buildPythonSessionPolicy(tc, approvals, broker),
		Roots:          roots,
		RootSpecs:      rootSpecs,
		Editor:         editorBridge,
		MutationDoor:   mutationDoor,
	}
}

// buildPythonSessionPolicy wires Painted Wolf's session egress destination
// policy and approval broker into Portable Python's OperationObserver.
// Sensitive effects fail closed whenever session identity or destination
// approval is missing; under PostureAsk/PostureStrict without a synchronous
// egress resolver, outbound HTTP holds in the composed durable ApprovalBroker.
func buildPythonSessionPolicy(
	tc tools.ToolContext,
	approvals *settings.ApprovalStore,
	broker *pythonadmission.ApprovalBroker,
) pythonadmission.PolicyEvaluator {
	return func(ctx context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
		switch op.Family {
		case pythonruntime.EffectHTTP:
			host := strings.TrimSpace(op.Target.RootID)
			if host == "" || strings.TrimSpace(tc.Identity.SessionID) == "" {
				return pythonadmission.PolicyDecision{
					Kind:      pythonruntime.DecisionStop,
					Condition: pythonadmission.ConditionEffectDenied,
					Reason:    "outbound HTTP blocked: missing session identity or destination host",
				}
			}
			method := ""
			if m, ok := op.Args["method"].(string); ok {
				method = m
			}
			cmd := confine.EgressCommand{
				SessionID:     tc.Identity.SessionID,
				RootSessionID: tc.Identity.RootSessionID,
				ProjectID:     tc.Identity.ProjectID,
				ProjectDir:    tc.ActiveRootPath(),
				ToolCallID:    tc.Identity.ToolCallID,
				ToolName:      "python",
				DeclaredHosts: []string{host},
			}
			if approvals != nil {
				ref := settings.ProjectRef{ID: cmd.ProjectID, Dir: cmd.ProjectDir}
				if rule, ok := settings.EvaluateHostRule(approvals.EffectiveConfig(ref).Rules, host); ok {
					switch rule.Effect {
					case settings.ApprovalEffectDeny:
						return pythonadmission.PolicyDecision{
							Kind:      pythonruntime.DecisionStop,
							Condition: pythonadmission.ConditionEffectDenied,
							Reason:    fmt.Sprintf("outbound HTTP to %s denied by host approval rule", host),
						}
					case settings.ApprovalEffectAsk:
						if broker != nil && !confine.HasEgressResolver() {
							return pythonadmission.PolicyDecision{
								Kind:   pythonruntime.DecisionHold,
								Reason: fmt.Sprintf("outbound HTTP %s to %s requires session approval", method, host),
							}
						}
					}
				}
			}
			if !confine.HasEgressResolver() && confine.EffectivePosture(cmd) == confine.PostureAsk && broker != nil {
				return pythonadmission.PolicyDecision{
					Kind:   pythonruntime.DecisionHold,
					Reason: fmt.Sprintf("outbound HTTP %s to %s requires session approval", method, host),
				}
			}
			if !confine.DecideAttributedHTTPRequest(ctx, cmd, host, method, op.Target.RelPath) {
				return pythonadmission.PolicyDecision{
					Kind:      pythonruntime.DecisionStop,
					Condition: pythonadmission.ConditionEffectDenied,
					Reason:    fmt.Sprintf("outbound HTTP to %s denied by session egress policy", host),
				}
			}
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}

		case pythonruntime.EffectPreviewListener:
			if strings.TrimSpace(tc.Identity.SessionID) == "" || tc.Source.AskMode {
				return pythonadmission.PolicyDecision{
					Kind:      pythonruntime.DecisionStop,
					Condition: pythonadmission.ConditionEffectDenied,
					Reason:    "preview listener blocked: requires active non-ask session",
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

// buildPythonRoots preserves logical root IDs and labels while addressing the
// same physical view as command. Worker writes go to the worker branch.
func buildPythonRoots(tc tools.ToolContext, readOnly bool) ([]pythondocuments.HostRootConfig, []pythondocuments.RootSpec) {
	roots := make([]pythondocuments.HostRootConfig, 0, len(tc.Source.Roots))
	specs := make([]pythondocuments.RootSpec, 0, len(tc.Source.Roots))
	active, _ := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	for _, root := range tc.Source.Roots {
		if root.Path == "" || root.ID == "" {
			continue
		}
		dir := root.Path
		if branchRoot := tc.Source.WorkerBranchRoot; branchRoot != "" {
			dir = branchRoot
			if len(tc.Source.Roots) > 1 {
				subdir, err := projectroot.BranchDirForID(root.ID)
				if err != nil {
					continue
				}
				dir = filepath.Join(dir, subdir)
			}
		}
		branch, err := tc.SourceBranch(root.ID)
		if err != nil {
			continue
		}
		label := root.Label
		if label == "" {
			label = root.ID
		}
		roots = append(roots, pythondocuments.HostRootConfig{ID: root.ID, Branch: branch.String(), Dir: dir, ReadOnly: readOnly})
		specs = append(specs, pythondocuments.RootSpec{
			ID: root.ID, Label: label, Branch: branch.String(), Default: root.ID == active.ID, ReadOnly: readOnly,
		})
	}
	return roots, specs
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

func registerCommandTools(
	reg *tools.DefaultRegistry,
	runner *hostcmd.Runner,
	boundary *sandbox.Boundary,
	commandTool **command.CommandTool,
	verifyTool **native.VerifyTool,
	commandOutputTool **command.CommandOutputTool,
	commandStopTool **command.CommandStopTool,
) error {
	var pyRunner *portablePythonRunner
	return registerCommandToolsWithPython(reg, runner, boundary, nil, commandTool, verifyTool, commandOutputTool, commandStopTool, &pyRunner)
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
		DirectPythonOffered: func(tc tools.ToolContext) bool {
			// Only report direct `python` as offered when the actual projected
			// turn offer explicitly includes it. Never infer an offer from
			// profile eligibility alone when the turn offer is unknown.
			return slices.Contains(tc.Turn.TurnOfferedToolNames, "python")
		},
		Builtins: func(tc tools.ToolContext, nested commandprogram.NestedCommand, bound command.NativeBindings) map[string]commandprogram.OperationDispatcher {
			return hostUtilities.Builtins(tc, nested, bound)
		},
	}
	*commandTool = &command.CommandTool{Runner: runner, Boundary: boundary, FailureTracker: ft, Programs: programs}
	*verifyTool = &native.VerifyTool{Programs: programs}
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
