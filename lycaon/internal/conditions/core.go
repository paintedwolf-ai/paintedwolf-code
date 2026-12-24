package conditions

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// EvidenceReader loads anchored evidence for gate predicates.
type EvidenceReader interface {
	LatestEvidence(ctx context.Context, projectDir, runID, taskID string, gateType evidence.GateType, scope inspector.EvidenceScope) (*evidence.Record, error)
}

// SourceSnapshotReader resolves the immutable source identity used by scan gates.
type SourceSnapshotReader interface {
	SourceSnapshotID(ctx context.Context, projectDir string) (string, error)
}

// CoreDeps supplies host services for reusable core vocabulary evaluators.
type CoreDeps struct {
	SessionWorkIDs          func(ctx context.Context, sessionID string) ([]string, error)
	Evidence                EvidenceReader
	PlanCloseout            func(ctx context.Context, sessionID string) (bool, error)
	SourceVerifyPassed      func(ctx context.Context, sessionID string) (bool, error)
	DeliveryReported        func(ctx context.Context, sessionID, runID, phase string) (bool, error)
	ScanLedger              ScanLedger
	SourceSnapshots         SourceSnapshotReader
	ScanProactiveCategories []api.ScanCategory
	SecurityScannersEnabled func() bool
	GroundingBlocked        func(ctx context.Context, sessionID string) (bool, error)
	DoomLoopExceeded        func(ctx context.Context, sessionID string) (bool, error)
	ApprovalDenied          func(ctx context.Context, sessionID string) (bool, error)
}

// RegisterCoreConditions registers reusable core workflow vocabulary evaluators.
func RegisterCoreConditions(reg *ConditionRegistry, deps CoreDeps) error {
	if reg == nil {
		return nil
	}
	if err := registerCoreWorkflowRun(reg); err != nil {
		return err
	}
	if err := registerCoreUserInteraction(reg); err != nil {
		return err
	}
	if err := registerCorePosture(reg); err != nil {
		return err
	}
	if err := registerCoreTools(reg); err != nil {
		return err
	}
	if err := registerCoreSpawnGuards(reg, deps); err != nil {
		return err
	}
	if err := registerCoreGrounding(reg, deps); err != nil {
		return err
	}
	if err := registerCoreEvidence(reg, deps); err != nil {
		return err
	}
	if err := registerCoreHostGuards(reg, deps); err != nil {
		return err
	}
	if err := registerCoreCompleteWhen(reg, deps); err != nil {
		return err
	}
	if err := registerCoreRuleFacts(reg); err != nil {
		return err
	}
	return registerCoreVars(reg)
}

func registerCoreWorkflowRun(reg *ConditionRegistry) error {
	if err := reg.Register("choice_transition_required", func(EvalContext) (bool, error) {
		return false, nil
	}); err != nil {
		return err
	}
	if err := reg.Register("workflow_active", func(ec EvalContext) (bool, error) {
		return ec.RunStatus == api.WorkflowRunStatusRunning, nil
	}); err != nil {
		return err
	}
	if err := reg.Register("workflow_paused", func(ec EvalContext) (bool, error) {
		return ec.RunStatus == api.WorkflowRunStatusPaused, nil
	}); err != nil {
		return err
	}
	if err := reg.Register("workflow_not_runnable", func(ec EvalContext) (bool, error) {
		switch ec.RunStatus {
		case api.WorkflowRunStatusRunning, "":
			return false, nil
		case api.WorkflowRunStatusPaused, api.WorkflowRunStatusPausedOnChild,
			api.WorkflowRunStatusComplete, api.WorkflowRunStatusFailed,
			api.WorkflowRunStatusCanceled, api.WorkflowRunStatusInterrupted:
			return true, nil
		default:
			return false, fmt.Errorf("unknown workflow run status %q", ec.RunStatus)
		}
	}); err != nil {
		return err
	}
	if err := reg.RegisterParameterized("phase_is:", func(ec EvalContext) (bool, error) {
		want := suffixAfter(ec.ConditionID, "phase_is:")
		return want != "" && ec.Phase == want, nil
	}); err != nil {
		return err
	}
	return reg.RegisterParameterized("phase_skipped:", func(ec EvalContext) (bool, error) {
		id := suffixAfter(ec.ConditionID, "phase_skipped:")
		return id != "" && phaseSkipped(ec.Vars, id), nil
	})
}

func registerCoreUserInteraction(reg *ConditionRegistry) error {
	prefixes := []struct {
		prefix string
		fn     func(EvalContext) (bool, error)
	}{
		{"user_feedback_pending:", func(ec EvalContext) (bool, error) {
			id := suffixAfter(ec.ConditionID, "user_feedback_pending:")
			return id != "" && phaseBucketPending(ec.Vars, "user_feedback", id), nil
		}},
		{"user_feedback_received:", func(ec EvalContext) (bool, error) {
			id := suffixAfter(ec.ConditionID, "user_feedback_received:")
			return id != "" && phaseBucketReceived(ec.Vars, "user_feedback", id), nil
		}},
		{"user_decision_pending:", func(ec EvalContext) (bool, error) {
			id := suffixAfter(ec.ConditionID, "user_decision_pending:")
			return id != "" && phaseBucketPending(ec.Vars, "user_decision", id), nil
		}},
		{"user_decision_received:", func(ec EvalContext) (bool, error) {
			id := suffixAfter(ec.ConditionID, "user_decision_received:")
			return id != "" && phaseBucketReceived(ec.Vars, "user_decision", id), nil
		}},
		{"user_decision:", func(ec EvalContext) (bool, error) {
			rest := suffixAfter(ec.ConditionID, "user_decision:")
			parts := strings.SplitN(rest, ",", 2)
			if len(parts) != 2 || strings.TrimSpace(parts[0]) == "" {
				return false, nil
			}
			return phaseBucketChoice(ec.Vars, strings.TrimSpace(parts[0]), parts[1]), nil
		}},
		{"hitl_consulted:", func(ec EvalContext) (bool, error) {
			id := suffixAfter(ec.ConditionID, "hitl_consulted:")
			return id != "" && BoolVar(ec.Vars, "hitl_consulted:"+id), nil
		}},
	}
	for _, p := range prefixes {
		if err := reg.RegisterParameterized(p.prefix, p.fn); err != nil {
			return err
		}
	}
	return nil
}

func registerCorePosture(reg *ConditionRegistry) error {
	if err := reg.Register("session_is_agent_mode", func(ec EvalContext) (bool, error) {
		return ec.SessionMode != api.SessionModeAsk, nil
	}); err != nil {
		return err
	}
	return reg.RegisterParameterized("posture_is:", func(ec EvalContext) (bool, error) {
		want := suffixAfter(ec.ConditionID, "posture_is:")
		return want != "" && string(ec.SessionPosture) == want, nil
	})
}

func registerCoreTools(reg *ConditionRegistry) error {
	entries := []struct {
		name string
		fn   ConditionFunc
	}{
		{"high_risk_tool", func(ec EvalContext) (bool, error) {
			return isHighRiskTool(ec.ToolName, ec.ToolArgs), nil
		}},
		{"tool_is_state", func(ec EvalContext) (bool, error) {
			return toolcontract.InvocationClassesOf(ec.ToolName).State, nil
		}},
		{"tool_is_delegation", func(ec EvalContext) (bool, error) {
			return toolcontract.InvocationClassesOf(ec.ToolName).Delegation, nil
		}},
		{"tool_is_handoff", func(ec EvalContext) (bool, error) {
			return toolcontract.InvocationClassesOf(ec.ToolName).Handoff, nil
		}},
		{"tool_is_task", func(ec EvalContext) (bool, error) {
			return toolcontract.InvocationClassesOf(ec.ToolName).Task, nil
		}},
		{"tool_names_agent", func(ec EvalContext) (bool, error) {
			_, ok := namedAgent(ec.ToolName, ec.ToolArgs)
			return ok, nil
		}},
		// The compiled axis avoids a tools → guidance → conditions import cycle.
		{"tool_is_write", func(ec EvalContext) (bool, error) {
			return toolIsWrite(ec), nil
		}},
		{"tool_is_command", func(ec EvalContext) (bool, error) {
			return ec.ToolName == toolcontract.ToolCommand, nil
		}},
		{"tool_is_scan_pack", func(ec EvalContext) (bool, error) {
			return ec.ToolName == toolcontract.ToolScanPack, nil
		}},
	}
	for _, e := range entries {
		if err := reg.Register(e.name, e.fn); err != nil {
			return err
		}
	}
	return reg.RegisterParameterized("agent_is:", func(ec EvalContext) (bool, error) {
		want := suffixAfter(ec.ConditionID, "agent_is:")
		if want == "" || !toolcontract.InvocationClassesOf(ec.ToolName).Task {
			return false, nil
		}
		agent, _ := ec.ToolArgs["agent_type"].(string)
		return strings.EqualFold(strings.TrimSpace(agent), want), nil
	})
}

// toolIsWrite reads the call's effect: the one its bound operation declares, or
// the one its contract declares for these arguments.
func toolIsWrite(ec EvalContext) bool {
	if ec.NativeOperation != nil {
		if effects := ec.NativeOperation.Effects(); effects != 0 {
			mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
			return effects.Allows(mutation)
		}
		facts := ec.NativeOperation.Definition().ReadOnlyFacts()
		return facts.Contract.WritesFiles(ec.ToolArgs) || toolcontract.MutatesContent(facts.Identity)
	}
	if ec.ReachedEffect != nil {
		mutation, _ := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
		return ec.ReachedEffect.Effects.Allows(mutation)
	}
	if toolcontract.MutatesContent(ec.ToolName) {
		return true
	}
	contract, ok := toolcontract.Lookup(ec.ToolName)
	return ok && contract.WritesFiles(ec.ToolArgs)
}

func registerCoreSpawnGuards(reg *ConditionRegistry, deps CoreDeps) error {
	if err := reg.Register("disallowed_agent", func(ec EvalContext) (bool, error) {
		return matchDisallowedAgent(ec), nil
	}); err != nil {
		return err
	}
	return reg.Register("doom_loop_exceeded", func(ec EvalContext) (bool, error) {
		if deps.DoomLoopExceeded == nil || ec.SessionID == "" {
			return false, nil
		}
		return deps.DoomLoopExceeded(ec.Ctx, ec.SessionID)
	})
}

func registerCoreGrounding(reg *ConditionRegistry, deps CoreDeps) error {
	return reg.Register("grounding_blocked", func(ec EvalContext) (bool, error) {
		if deps.GroundingBlocked == nil || ec.SessionID == "" {
			return false, nil
		}
		return deps.GroundingBlocked(ec.Ctx, ec.SessionID)
	})
}

func registerCoreEvidence(reg *ConditionRegistry, deps CoreDeps) error {
	if err := reg.RegisterParameterized("evidence_passed:", func(ec EvalContext) (bool, error) {
		if gateSatisfiedInVars(ec.Vars, ec.ConditionID) {
			return true, nil
		}
		evType := suffixAfter(ec.ConditionID, "evidence_passed:")
		return evidenceSatisfied(deps, ec, evidence.GateType(evType), true)
	}); err != nil {
		return err
	}
	if err := reg.RegisterParameterized("evidence_missing:", func(ec EvalContext) (bool, error) {
		evType := suffixAfter(ec.ConditionID, "evidence_missing:")
		ok, err := evidenceSatisfied(deps, ec, evidence.GateType(evType), true)
		return !ok && err == nil, err
	}); err != nil {
		return err
	}
	return reg.RegisterParameterized("gate_passed:", func(ec EvalContext) (bool, error) {
		gate := suffixAfter(ec.ConditionID, "gate_passed:")
		if gate == "closeout" {
			ok, err := closeoutGatesPassed(deps, ec)
			return ok, err
		}
		return gateSatisfiedInVars(ec.Vars, gate), nil
	})
}

func evidenceSatisfied(deps CoreDeps, ec EvalContext, evType evidence.GateType, requireAnchored bool) (bool, error) {
	// Integrated checks describe current source; leg-scoped evidence describes that leg.
	if (evType == evidence.GateTypeVerify || evType == evidence.GateTypeTest) &&
		strings.TrimSpace(ec.EvidenceLegID) == "" && strings.TrimSpace(ec.EvidenceWorkspaceID) == "" &&
		deps.SourceVerifyPassed != nil {
		return deps.SourceVerifyPassed(ec.Ctx, ec.SessionID)
	}
	if deps.Evidence == nil || evType == "" {
		return false, nil
	}
	if evType == evidence.GateTypeSecurity {
		return securityEvidenceSatisfied(deps, ec, requireAnchored)
	}
	runID := evidenceRunID(ec)
	if runID == "" {
		return false, nil
	}
	var taskIDs []string
	if legScope := strings.TrimSpace(ec.EvidenceLegID); legScope != "" {
		taskIDs = []string{legScope}
	} else if deps.SessionWorkIDs != nil {
		ids, err := deps.SessionWorkIDs(ec.Ctx, ec.SessionID)
		if err != nil {
			return false, err
		}
		taskIDs = ids
	} else if phase := strings.TrimSpace(ec.Phase); phase != "" {
		taskIDs = []string{phase}
	} else if sess := strings.TrimSpace(ec.SessionID); sess != "" {
		taskIDs = []string{sess}
	}
	if len(taskIDs) == 0 {
		return false, nil
	}
	scope := inspector.EvidenceScope{
		LegID:       strings.TrimSpace(ec.EvidenceLegID),
		WorkspaceID: strings.TrimSpace(ec.EvidenceWorkspaceID),
	}
	for _, taskID := range taskIDs {
		rec, err := deps.Evidence.LatestEvidence(ec.Ctx, ec.ProjectDir, runID, taskID, evType, scope)
		if err != nil {
			return false, err
		}
		if rec == nil {
			return false, nil
		}
		if requireAnchored {
			ok, _ := inspector.EvidenceAnchored(*rec)
			if !ok {
				return false, nil
			}
		}
	}
	return true, nil
}

func evidenceRunID(ec EvalContext) string {
	if id := strings.TrimSpace(ec.WorkflowRunID); id != "" {
		return id
	}
	return strings.TrimSpace(ec.SessionID)
}

func gateSatisfiedInVars(vars map[string]any, gate string) bool {
	gates := nestedMap(vars, "gates")
	if gates == nil {
		return false
	}
	return BoolVar(gates, gate)
}

func registerCoreHostGuards(reg *ConditionRegistry, deps CoreDeps) error {
	if err := reg.Register(policycode.ApprovalDenied.String(), func(ec EvalContext) (bool, error) {
		if deps.ApprovalDenied == nil || ec.SessionID == "" {
			return false, nil
		}
		return deps.ApprovalDenied(ec.Ctx, ec.SessionID)
	}); err != nil {
		return err
	}
	return reg.Register("iteration_cap_near", func(ec EvalContext) (bool, error) {
		return BoolVar(ec.Vars, "iteration_cap_near"), nil
	})
}

func registerCoreCompleteWhen(reg *ConditionRegistry, deps CoreDeps) error {
	entries := []struct {
		name string
		fn   ConditionFunc
	}{
		{"topology_stage_complete", func(ec EvalContext) (bool, error) {
			return topologyStageComplete(ec.Vars, ec.BindTopologyStage), nil
		}},
		{"parallel_stages_complete", func(ec EvalContext) (bool, error) {
			return parallelStagesComplete(ec.Vars, ec.BindParallelGroup), nil
		}},
		{"delegation_closeout_complete", func(ec EvalContext) (bool, error) {
			if deps.PlanCloseout == nil {
				return false, nil
			}
			return deps.PlanCloseout(ec.Ctx, ec.SessionID)
		}},
		{"delivery_gates_passed", func(ec EvalContext) (bool, error) {
			if deps.DeliveryReported == nil {
				return false, nil
			}
			reported, err := deps.DeliveryReported(ec.Ctx, ec.SessionID, ec.WorkflowRunID, ec.Phase)
			if err != nil || !reported {
				return false, err
			}
			return deliveryGatesPassed(deps, ec)
		}},
		{"closeout_gates_passed", func(ec EvalContext) (bool, error) {
			return closeoutGatesPassed(deps, ec)
		}},
		{"orchestration_complete", func(ec EvalContext) (bool, error) {
			return BoolVar(ec.Vars, "orchestration_complete"), nil
		}},
	}
	for _, e := range entries {
		if err := reg.Register(e.name, e.fn); err != nil {
			return err
		}
	}
	return nil
}

func closeoutGatesPassed(deps CoreDeps, ec EvalContext) (bool, error) {
	ok, err := deliveryGatesPassed(deps, ec)
	if err != nil || !ok {
		return false, err
	}
	return evidenceSatisfied(deps, ec, evidence.GateTypeVerify, true)
}

func deliveryGatesPassed(deps CoreDeps, ec EvalContext) (bool, error) {
	if deps.PlanCloseout == nil {
		return false, nil
	}
	ok, err := deps.PlanCloseout(ec.Ctx, ec.SessionID)
	if err != nil || !ok {
		return false, err
	}
	if deps.ScanLedger != nil {
		securityOK, err := securityEvidenceSatisfied(deps, ec, true)
		if err != nil || !securityOK {
			return false, err
		}
	}
	return true, nil
}

func registerCoreRuleFacts(reg *ConditionRegistry) error {
	facts := []struct {
		name string
		fn   ConditionFunc
	}{
		{"posture_is_spec", func(ec EvalContext) (bool, error) {
			return ec.SessionPosture == api.SessionPostureSpec, nil
		}},
		{"posture_is_build", func(ec EvalContext) (bool, error) {
			return ec.SessionPosture == api.SessionPostureBuild, nil
		}},
		{"posture_is_orchestrate", func(ec EvalContext) (bool, error) {
			return ec.SessionPosture == api.SessionPostureOrchestrate, nil
		}},
		{"posture_is_vet", func(ec EvalContext) (bool, error) {
			return ec.SessionPosture == api.SessionPostureVet, nil
		}},
		{"posture_unresolved", func(ec EvalContext) (bool, error) {
			return ec.SessionPosture == "", nil
		}},
		{"agent_is_plan_writer", func(ec EvalContext) (bool, error) {
			agent, _ := ec.ToolArgs["agent_type"].(string)
			return agentWritesPlans(agent), nil
		}},
	}
	for _, fact := range facts {
		if reg.Has(fact.name) {
			continue
		}
		if err := reg.Register(fact.name, fact.fn); err != nil {
			return err
		}
	}
	return nil
}

// namedAgent is the agent a worker-round call names: a task dispatch always,
// and another round-starting call when it changes the worker's agent.
func namedAgent(name string, args map[string]any) (string, bool) {
	classes := toolcontract.ClassesOf(name)
	if !classes.Has(toolcontract.ClassStartsWorkerRound) {
		return "", false
	}
	agent, _ := args["agent_type"].(string)
	agent = strings.TrimSpace(agent)
	return agent, classes.Has(toolcontract.ClassTaskDispatch) || agent != ""
}

// isHighRiskTool classifies workflow state, handoffs, delegation, and worker
// rounds on an agent whose profile can change files.
func isHighRiskTool(name string, args map[string]any) bool {
	classes := toolcontract.InvocationClassesOf(name)
	if classes.State || classes.Handoff || classes.Delegation {
		return true
	}
	return NamedAgentChangesFiles(name, args)
}

// NamedAgentChangesFiles reports a worker-round call whose named agent's tool
// profile grants a tool that changes files.
func NamedAgentChangesFiles(name string, args map[string]any) bool {
	agent, ok := namedAgent(name, args)
	return ok && agentProfileChangesFiles(agent)
}

// agentProfileChangesFiles reports whether agent's tool profile grants a tool
// whose contract declares the file-change capability.
func agentProfileChangesFiles(agent string) bool {
	profileID, ok := agentdef.ToolProfileFor(agent)
	if !ok {
		return false
	}
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return false
	}
	for _, profile := range profiles {
		if profile.ID != profileID {
			continue
		}
		for tool, granted := range profile.Tools {
			if granted && toolcontract.ChangesFiles(tool) && profile.ToolAllowed(tool) {
				return true
			}
		}
	}
	return false
}

// matchDisallowedAgent treats a nil roster as unrestricted and an empty roster as closed.
func matchDisallowedAgent(ec EvalContext) bool {
	agent, ok := namedAgent(ec.ToolName, ec.ToolArgs)
	if !ok || ec.AllowedAgents == nil {
		return false
	}
	if agent == "" {
		return len(ec.AllowedAgents) == 0
	}
	for _, allowed := range ec.AllowedAgents {
		if strings.EqualFold(allowed, agent) {
			return false
		}
	}
	return true
}
