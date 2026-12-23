package toolfeedback

import (
	"context"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/people"
)

// BlockPlane evaluates policy decisions and renders typed rejections without changing their codes.
type BlockPlane struct {
	Pipeline   *oar.GuardPipeline
	Renderer   *oar.Renderer
	MCPCatalog oar.MCPCatalogView // optional; fills MCP structural facts
}

func fillOccurrenceIdentity(ctx context.Context, gc *oar.GuardContext) {
	if gc == nil {
		return
	}
	tools.RegisterRecoveryFacts(ctx, gc)
	sess := curationctx.SessionFrom(ctx)
	gc.Session.SessionID = sess.SessionID
	gc.Session.Principal = sess.OwnerPersonID
	gc.Session.SessionPosture = sess.Posture
	gc.Session.SessionMode = sess.Mode
	gc.Session.Surface = sess.Surface
	gc.ObserveSessionRole(sess.SessionID, sess.ParentSessionID)
	if caller, ok := people.Caller(ctx); ok {
		gc.Session.Principal = caller.ID
		gc.Session.PrincipalRoles = []string{string(caller.Role)}
	}
}

// Enforces reports whether catalog anchor is under OAR block-plane authority.
func (bp *BlockPlane) Enforces(anchor string) bool {
	return bp != nil && bp.Pipeline != nil && bp.Pipeline.AnchorEnforced(anchor)
}

// Evaluate runs EvaluateBlock after optional observation fill (MCP pre/post).
// Returns a formatted reject when OAR fires a block Decision.
func (bp *BlockPlane) Evaluate(ctx context.Context, anchor, tool, profile string, args map[string]any, observe func(*oar.GuardContext) error) error {
	decision, err := bp.evaluateBlock(ctx, anchor, tool, profile, args, observe)
	if err != nil || decision == nil {
		return err
	}
	if bp.Renderer == nil {
		return toolrejection.FormatDecisionReject(decision.RaisedCode(), nil, nil)
	}
	rendered, rerr := bp.Renderer.Render(ctx, oar.StageFromAnchor(anchor), decision)
	if rerr != nil {
		return rerr
	}
	if rd, ok := oar.FirstBlock(rendered); ok && rd.Text != "" {
		return guidance.NewRefusal(rd.Decision.RaisedCode(), rd.Text).WithPolicyCopy(rd.Decision.Copy).WithDetails(oar.PolicyDecisionDetails(anchor, rd.Decision.Rule, nil, rd.Decision.Data), nil)
	}
	return toolrejection.FormatDecisionReject(decision.RaisedCode(), nil, nil)
}

// evaluateBlock keeps one occurrence/fact/effect algorithm for both interfaces.
func (bp *BlockPlane) evaluateBlock(ctx context.Context, anchor, tool, profile string, args map[string]any, observe func(*oar.GuardContext) error) (*oar.Decision, error) {
	if bp == nil || bp.Pipeline == nil {
		return nil, nil
	}
	if !bp.Pipeline.AnchorEnforced(anchor) {
		return nil, nil
	}
	gc := oar.NewGuardContext()
	gc.ObserveToolCall(tool, args)
	fillOccurrenceIdentity(ctx, gc)
	gc.Session.PermissionProfile = profile
	gc.Progress.VerifyHasCommand = commandsurface.HasCommandInput(args)
	gc.DeriveToolClassFacts()
	if observe != nil {
		if err := observe(gc); err != nil {
			return nil, err
		}
	} else if bp.MCPCatalog != nil {
		oar.ObserveMCPStructuralPre(gc, tool, bp.MCPCatalog)
	}
	res, err := bp.Pipeline.EvaluateBlock(ctx, anchor, gc)
	if err != nil {
		return nil, err
	}
	if res == nil || !res.Enforced || res.Decision == nil {
		return nil, nil
	}
	if res.Decision.Effect != oarcore.EffectBlock {
		return nil, nil
	}
	return res.Decision, nil
}

// RejectFromObservation runs EvaluateBlock for anchor with ToolReject as facts.
func (bp *BlockPlane) RejectFromObservation(ctx context.Context, anchor, tool, profile string, args map[string]any, tr *toolrejection.ToolReject) error {
	return bp.rejectFromObservation(ctx, anchor, tool, profile, args, tr, nil)
}

func (bp *BlockPlane) rejectFromObservation(ctx context.Context, anchor, tool, profile string, args map[string]any, tr *toolrejection.ToolReject, observe func(*oar.GuardContext) error) error {
	if bp == nil || bp.Pipeline == nil || tr == nil {
		return nil
	}
	if !bp.Pipeline.AnchorEnforced(anchor) {
		return nil
	}
	gc := oar.NewGuardContext()
	gc.ObserveToolCall(tool, args)
	fillOccurrenceIdentity(ctx, gc)
	gc.Session.PermissionProfile = profile
	gc.Progress.VerifyHasCommand = commandsurface.HasCommandInput(args)
	gc.DeriveToolClassFacts()
	if bp.MCPCatalog != nil {
		oar.ObserveMCPStructuralPre(gc, tool, bp.MCPCatalog)
	}
	ApplyToolRejectObservations(gc, tr)
	publishPythonOARFacts(gc, tr)
	if observe != nil {
		if err := observe(gc); err != nil {
			return err
		}
	}
	// Discovery is a live host projection. Never replay observations from
	// historical arguments or stored rejection details.
	delete(gc.ObservationData, "database_discovery")
	delete(gc.ObservationData, "database_relation")
	// The live resolver checks the session, profile and root grant. The
	// next-step evaluator alone checks whether the recipient can invoke the
	// complete proposed program before emitting any call.
	if tr.DatabaseDiscovery != nil && gc.Reach.AcceptsField("command", "command") {
		if operand, relation := tr.DatabaseDiscovery(ctx, gc.Session.SessionID, profile); operand != "" {
			gc.ObservationData["database_discovery"] = operand
			gc.ObservationData["database_relation"] = relation
		}
	}
	res, err := bp.Pipeline.EvaluateBlock(ctx, anchor, gc)
	if err != nil {
		if gc.ObservedRejectCode.IsZero() {
			return err
		}
		return toolrejection.RenderRejectBlock(gc.ObservedRejectCode, tr.Data, tr, nil)
	}
	if res == nil || !res.Enforced || res.Decision == nil {
		return nil
	}
	if !gc.ObservedRejectCode.IsZero() && res.Decision.Code.String() != gc.ObservedRejectCode.String() {
		return toolrejection.RenderRejectBlock(gc.ObservedRejectCode, tr.Data, tr, nil)
	}
	if res.Decision.Effect != oarcore.EffectBlock {
		return nil
	}
	if bp.Renderer == nil {
		return toolrejection.RenderRejectBlock(res.Decision.RaisedCode(), tr.Data, tr, nil)
	}
	rendered, rerr := bp.Renderer.Render(ctx, oar.StageFromAnchor(anchor), res.Decision)
	if rerr != nil {
		if gc.ObservedRejectCode.IsZero() {
			return rerr
		}
		return toolrejection.RenderRejectBlock(gc.ObservedRejectCode, tr.Data, tr, nil)
	}
	if rd, ok := oar.FirstBlock(rendered); ok && rd.Text != "" {
		return guidance.NewRefusal(rd.Decision.RaisedCode(), rd.Text).WithPolicyCopy(rd.Decision.Copy).WithDetails(oar.PolicyDecisionDetails(anchor, rd.Decision.Rule, tr.Data, rd.Decision.Data), nil).WithCause(tr)
	}
	return toolrejection.RenderRejectBlock(res.Decision.RaisedCode(), tr.Data, tr, nil)
}

// ApplyToolRejectObservations publishes ToolReject as GuardContext facts.
func ApplyToolRejectObservations(gc *oar.GuardContext, tr *toolrejection.ToolReject) {
	if gc == nil || tr == nil {
		return
	}
	code := tr.Code
	gc.ObservedRejectCode = code
	if denied, _ := tr.Data[commandsurface.RejectModeDenied].(bool); denied {
		gc.Rejection.ModeDenied = true
	}
	if code == policycode.FindingUngrounded && tr.FindingBreakerBlocked {
		gc.Grounding.GroundingEscalated = true
	}
	if tr.CapabilityContract != nil {
		snapshot := *tr.CapabilityContract
		gc.Invocation.CapabilityContract = &snapshot
	}
	if tr.ReviewDetails != nil {
		gc.ReviewObservation = tr.ReviewDetails
	}
	// Only argument validation failures inform the next invocation.
	if tr.ArgumentValidation {
		gc.Invocation.ArgValidationErrors = AppendUnique(gc.Invocation.ArgValidationErrors, code.String())
		gc.Invocation.ArgValidationReason, _ = tr.Data["reason"].(string)
		gc.Invocation.ArgValidationField, _ = tr.Data["field"].(string)
	}
	if !code.IsZero() {
		gc.PutRejectData(code.String(), tr.Data)
		if gc.Invocation.Tool == "command" && stringFromMap(gc.ObservationData, "command") == "" {
			if stage := stringFromMap(tr.Data, "stopped_operation"); stage != "" {
				gc.ObservationData["command"] = stage
			}
		}
		if code == policycode.ToolCommandOperation {
			gc.ObserveCommandOperationReach()
		}
	}
	// MCP rules branch on the structured machine code.
	if strings.HasPrefix(strings.TrimSpace(gc.Invocation.Tool), "mcp_") {
		if mc := tr.MachineErrorCode(); mc != "" {
			gc.MCP.MCPErrorCode = mc
			gc.MCP.MCPCallOK = false
			shared := map[string]any{}
			for k, v := range tr.Data {
				shared[k] = v
			}
			shared["mcp_error_code"] = mc
			if strings.HasPrefix(mc, "MCP_SERVER_") {
				// Server codes use the namespace assigned at the MCP boundary.
				gc.ObservedRejectCode = policycode.McpCallFailed
				gc.PutRejectData(policycode.McpCallFailed.String(), shared)
			} else {
				// A host refusal keeps its own decision, details, and recovery.
				gc.PutRejectData(code.String(), shared)
			}
		}
	}
	obs := tr.ObservationToken()
	if obs == "" {
		return
	}
	applyObservationToken(gc, obs)
	switch code {
	case policycode.CommandNotArgv:
		gc.Invocation.CommandNotArgv = true
		gc.Rejection.PolicyDenied = true
	case policycode.ToolProfileDenied, policycode.CoordinatorToolDenied:
		gc.Rejection.PolicyDenied = true
	case policycode.WriteScopeDenied, policycode.CoordinatorReadOutsideScope, policycode.CoordinatorInvestigateDeniedPath:
		gc.Access.PathOutsideScope = true
		gc.Rejection.PolicyDenied = true
	}
}

func applyObservationToken(gc *oar.GuardContext, obs string) {
	switch obs {
	case "is_directory":
		gc.Rejection.IsDirectory = true
	case "not_found":
		gc.Rejection.NotFound = true
	case "path_denied":
		gc.Rejection.PathDenied = true
	case "bulk_denied":
		gc.Rejection.BulkDenied = true
	case "binary_denied":
		gc.Rejection.BinaryDenied = true
	case "mode_denied":
		gc.Rejection.ModeDenied = true
	case "path_escape":
		gc.Rejection.PathEscape = true
	case "beyond_eof":
		gc.Rejection.BeyondEOF = true
	case "not_running":
		gc.Rejection.NotRunning = true
	case "unsupported":
		gc.Rejection.Unsupported = true
	case "resource_limit":
		gc.Rejection.ResourceLimit = true
	case "conflict":
		gc.Rejection.Conflict = true
	case "path_required":
		gc.Rejection.PathRequired = true
	case "id_required":
		gc.Rejection.IDRequired = true
	case "policy_denied":
		gc.Rejection.PolicyDenied = true
	case "unknown_target":
		gc.Rejection.UnknownTarget = true
	case "missing":
		gc.Rejection.Missing = true
	case "forbidden":
		gc.Rejection.Forbidden = true
	case "selector_empty":
		gc.Rejection.SelectorEmpty = true
	case "selector_ambiguous":
		gc.Rejection.SelectorAmbiguous = true
	default:
		// Agent anchors have no active tool profile.
		gc.Rejection.RejectObservation = obs
	}
}

func AppendUnique(list []string, v string) []string {
	for _, existing := range list {
		if existing == v {
			return list
		}
	}
	return append(list, v)
}

// RejectObservation evaluates the intrinsic rejection feedback occurrence.
func (bp *BlockPlane) RejectObservation(ctx context.Context, tool, profile string, args map[string]any, tr *toolrejection.ToolReject) error {
	return bp.RejectFromObservation(ctx, oar.AnchorToolRejected, tool, profile, args, tr)
}
