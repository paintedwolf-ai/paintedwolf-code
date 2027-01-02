package inject

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

// ActiveWorkflowInjectSentinel marks active workflow renders.
const ActiveWorkflowInjectSentinel = "<!-- lycaon-workflow-runtime:v1 -->"

const maxPhaseIDPreview = 4

// PhaseExitView is the current phase's leave recipe.
type PhaseExitView struct {
	ReviewWorkIDs       map[string]string
	Kind                string
	DepthParam          string
	CoordinatorAdvances bool
	AdvancesOnGates     bool
	Repeats             bool
	OpenGates           []string
	DormantGates        []string
	UnreadGates         []string
	CompleteWhen        string
	ReviewLoopKey       string
	ReviewLoopCap       int
	FollowupAttempts    int
	// VerdictOutline and VerdictMembers describe the verdict that a review phase
	// accepts, on one line and member by member.
	VerdictOutline string
	VerdictMembers []VerdictMember
	// ReviewAgents is the verdict-owed reviewer roster for a review_loop phase.
	ReviewAgents      []string
	HumanApproval     bool
	InvokeWorkflowID  string
	ChoiceTransitions []PhaseExitChoiceArm
}

// VerdictMember is one member of a verdict, or of an object inside it.
type VerdictMember struct {
	Name     string
	About    string
	Depth    int
	Optional bool
	List     bool
	Values   []string
	Limit    int
}

// PhaseExitChoiceArm is one declared choice transition for inject teaching.
type PhaseExitChoiceArm struct {
	ID     string
	Label  string
	Actors []string
	// CoordinatorMayFire reports whether the coordinator is a declared actor,
	// so the template can tell it to take the exit or to stand down.
	CoordinatorMayFire bool
}

// WorkflowRuntimeSnapshot is workflow-generic runtime metadata for inject.
type WorkflowRuntimeSnapshot struct {
	ReportDocumentEnabled bool
	// PhaseOwesReport marks a phase gated on topology_report_delivered, with or
	// without a report document.
	PhaseOwesReport bool
	CloseoutRetries int
	// PhaseHumanApproval reports that the current phase declares human_approval.
	PhaseHumanApproval bool
	// PhaseRequireThreatModel reports that the current phase declares fanout.require_threat_model.
	PhaseRequireThreatModel bool
	// ReportRating is the rating a report document answers, when the workflow
	// declares one.
	CoverageReview string
	ReportRating   *ReportRatingView
	Topology       string
	// WaitsForUnread names the data the run waits for while it cannot be read.
	WaitsForUnread    string
	Phases            []WorkflowPhaseRow
	Blueprint         *BlueprintView
	BlueprintApproval *BlueprintApprovalView
	// FanoutPlan is rendered only while the current phase permits worker execution.
	FanoutPlan string
	// BlueprintBody supplies gate diagnostics.
	BlueprintBody string
	PhaseExit     *PhaseExitView
}

// BlueprintApprovalView is the authoritative approval state projected into a child run.
type BlueprintApprovalView struct {
	Status      string
	Origin      string
	ParentRunID string
}

// WorkflowGateState is one gate's live state.
// Dormant gates block advancement without rendering an obligation.
type WorkflowGateState struct {
	ID        string
	Satisfied bool
	Dormant   bool
	// Unread marks a gate whose source could not be read: it blocks advancement
	// and has neither passed nor failed.
	Unread bool
}

// Blocks reports that the gate keeps the phase from completing now.
func (g WorkflowGateState) Blocks() bool {
	return !g.Satisfied && !g.Dormant
}

// open reports that the gate was evaluated, does not hold and asks for work.
func (g WorkflowGateState) open() bool {
	return g.Blocks() && !g.Unread
}

// WorkflowPhaseRow carries live phase state for the template.
type WorkflowPhaseRow struct {
	ID                string
	CompleteWhen      string
	BindTopologyStage string
	// HostStartsWorkers reports that the host starts the phase's workers itself.
	HostStartsWorkers bool
	Gates             []WorkflowGateState
	Next              string
	Terminal          bool
}

// ActiveWorkflowPhaseView is one phase entry in the inject DTO.
type ActiveWorkflowPhaseView struct {
	ID        string
	IsCurrent bool
	Terminal  bool
}

// PendingFeedbackView is open-ended user feedback awaiting response.
type PendingFeedbackView struct {
	PhaseID string
	Prompt  string
}

type WorkflowRequestView struct {
	Status   string
	Text     string
	Source   string
	Sequence int
}

// ReportRatingView is a workflow's declared rating as a report fence answers it.
type ReportRatingView struct {
	// Question is what the report's rating answers.
	Question string
	// Levels names the declared levels, most severe first.
	Levels string
	// Dimensions are the answer keys, in declared order.
	Dimensions []string
	// Questions list each dimension with its question and allowed answers.
	Questions string
}

// ActiveWorkflowInjectData is the pongo data model for inject/active-workflow.md.
type ActiveWorkflowInjectData struct {
	ReportDocumentEnabled   bool
	PhaseRequireThreatModel bool
	CoverageReview          string
	ReportRating            *ReportRatingView
	WorkflowID              string
	WorkflowVersion         string
	RunID                   string
	RunStatus               string
	CurrentPhase            string
	CompleteWhen            string
	Topology                string
	TopologyPhaseID         string
	HostStartsWorkers       bool
	WaitsForUnread          string
	RequiresIsolation       bool
	CoordinatorBrief        string
	FanoutPlan              string
	FailedLeaves            []string
	UnsatisfiedGateLeaves   []string
	GateObligations         []prompts.GateObligation
	// AllowedAgents is the effective dispatchable roster.
	// ExcludedAgents includes each dispatch rejection code.
	AllowedAgents     []string
	ExcludedAgents    []ExcludedAgent
	PendingFeedback   *PendingFeedbackView
	Request           *WorkflowRequestView
	FeedbackPhases    []string
	DecisionPhases    []string
	Phases            []ActiveWorkflowPhaseView
	PhaseIndex        int // 1-based position of the current phase
	PhaseTotal        int
	NextPhase         string
	CurrentGates      []WorkflowGateState
	PhaseExit         *PhaseExitView
	BlueprintApproval *BlueprintApprovalView
}

// UnsatisfiedGateIDs returns the gates that were evaluated and do not hold yet.
func UnsatisfiedGateIDs(gates []WorkflowGateState) []string {
	if len(gates) == 0 {
		return nil
	}
	out := make([]string, 0, len(gates))
	for _, g := range gates {
		id := strings.TrimSpace(g.ID)
		if id == "" || !g.open() {
			continue
		}
		out = append(out, id)
	}
	return out
}

// BuildActiveWorkflowInjectData maps a turn frame into the workflow inject.
func BuildActiveWorkflowInjectData(frame CoordinatorTurnFrame) ActiveWorkflowInjectData {
	runCtx := frame.RunContext
	snap := frame.Runtime
	failed := append([]string(nil), runCtx.FailedLeaves...)
	allowed := append([]string(nil), runCtx.AllowedAgents...)
	var excluded []ExcludedAgent
	if frame.Roster != nil {
		allowed = append([]string(nil), frame.Roster.Effective...)
		excluded = append([]ExcludedAgent(nil), frame.Roster.Excluded...)
	}
	out := ActiveWorkflowInjectData{
		WorkflowID:              strings.TrimSpace(runCtx.WorkflowID),
		WorkflowVersion:         strings.TrimSpace(runCtx.WorkflowVersion),
		RunID:                   strings.TrimSpace(runCtx.RunID),
		ReportDocumentEnabled:   snap.ReportDocumentEnabled,
		PhaseRequireThreatModel: snap.PhaseRequireThreatModel,
		CoverageReview:          snap.CoverageReview,
		ReportRating:            snap.ReportRating,
		RunStatus:               strings.TrimSpace(runCtx.RunStatus),
		CurrentPhase:            strings.TrimSpace(runCtx.CurrentPhase),
		Topology:                strings.TrimSpace(snap.Topology),
		WaitsForUnread:          snap.WaitsForUnread,
		RequiresIsolation:       runCtx.RequiresIsolation,
		CoordinatorBrief:        strings.TrimSpace(runCtx.CoordinatorBrief),
		FanoutPlan:              strings.TrimSpace(snap.FanoutPlan),
		FailedLeaves:            failed,
		AllowedAgents:           allowed,
		ExcludedAgents:          excluded,
		BlueprintApproval:       cloneBlueprintApprovalView(snap.BlueprintApproval),
	}
	if runCtx.PendingFeedback != nil {
		out.PendingFeedback = &PendingFeedbackView{
			PhaseID: strings.TrimSpace(runCtx.PendingFeedback.PhaseID),
			Prompt:  strings.TrimSpace(runCtx.PendingFeedback.Prompt),
		}
	}
	if runCtx.Request != nil {
		out.Request = &WorkflowRequestView{
			Status: strings.TrimSpace(runCtx.Request.Status), Source: strings.TrimSpace(runCtx.Request.Source),
			Text: strings.TrimSpace(runCtx.Request.Text), Sequence: runCtx.Request.Sequence,
		}
	}
	out.FeedbackPhases = previewFeedbackPhaseIDs(runCtx.FeedbackPhases)
	out.DecisionPhases = previewDecisionPhaseIDs(runCtx.DecisionPhases)

	current := out.CurrentPhase
	out.PhaseTotal = len(snap.Phases)
	for i, row := range snap.Phases {
		isCurrent := row.ID == current
		out.Phases = append(out.Phases, ActiveWorkflowPhaseView{
			ID:        row.ID,
			IsCurrent: isCurrent,
			Terminal:  row.Terminal,
		})
		if isCurrent {
			out.PhaseIndex = i + 1
			out.CompleteWhen = strings.TrimSpace(row.CompleteWhen)
			out.HostStartsWorkers = row.HostStartsWorkers
			out.CurrentGates = actionableGateStates(row.Gates)
			// Gated phases keep only live failed leaves.
			if len(row.Gates) > 0 {
				out.FailedLeaves = liveFailedLeaves(out.FailedLeaves, out.CurrentGates)
			}
			if next := strings.TrimSpace(row.Next); !row.Terminal && next != current {
				out.NextPhase = next
			}
			if out.Topology != "" {
				out.TopologyPhaseID = strings.TrimSpace(row.BindTopologyStage)
			}
		}
	}
	if snap.PhaseExit != nil {
		pe := *snap.PhaseExit
		pe.OpenGates = append([]string(nil), snap.PhaseExit.OpenGates...)
		pe.DormantGates = append([]string(nil), snap.PhaseExit.DormantGates...)
		pe.UnreadGates = append([]string(nil), snap.PhaseExit.UnreadGates...)
		pe.ReviewAgents = append([]string(nil), snap.PhaseExit.ReviewAgents...)
		if len(snap.PhaseExit.ChoiceTransitions) > 0 {
			pe.ChoiceTransitions = make([]PhaseExitChoiceArm, len(snap.PhaseExit.ChoiceTransitions))
			for i, arm := range snap.PhaseExit.ChoiceTransitions {
				pe.ChoiceTransitions[i] = PhaseExitChoiceArm{
					ID:                 arm.ID,
					Label:              arm.Label,
					Actors:             append([]string(nil), arm.Actors...),
					CoordinatorMayFire: arm.CoordinatorMayFire,
				}
			}
		}
		out.PhaseExit = &pe
	}
	out.UnsatisfiedGateLeaves = UnsatisfiedGateIDs(out.CurrentGates)
	return out
}

func cloneBlueprintApprovalView(in *BlueprintApprovalView) *BlueprintApprovalView {
	if in == nil {
		return nil
	}
	out := *in
	return &out
}

func actionableGateStates(gates []WorkflowGateState) []WorkflowGateState {
	if len(gates) == 0 {
		return nil
	}
	out := make([]WorkflowGateState, 0, len(gates))
	for _, gate := range gates {
		if !gate.Dormant {
			out = append(out, gate)
		}
	}
	return out
}

func liveFailedLeaves(failed []string, gates []WorkflowGateState) []string {
	if len(failed) == 0 || len(gates) == 0 {
		return nil
	}
	live := make(map[string]struct{}, len(gates))
	for _, gate := range gates {
		if gate.open() {
			live[strings.TrimSpace(gate.ID)] = struct{}{}
		}
	}
	out := make([]string, 0, len(failed))
	for _, leaf := range failed {
		leaf = strings.TrimSpace(leaf)
		if _, ok := live[leaf]; ok {
			out = append(out, leaf)
		}
	}
	return out
}

// AttachGateObligations projects details for unsatisfied gates.
func AttachGateObligations(ctx context.Context, data ActiveWorkflowInjectData, catalog *feedback.GateFeedbackCatalog, advanceWhenGateMet, planContent string, readerFacts map[string]any) ActiveWorkflowInjectData {
	if catalog == nil {
		return data
	}
	leaves := data.UnsatisfiedGateLeaves
	if len(leaves) == 0 {
		leaves = data.FailedLeaves
	}
	extras := feedback.PlanStubGateExtras(planContent)
	if data.PhaseExit != nil {
		extras = feedback.WithReviewAgents(extras, data.PhaseExit.ReviewAgents)
	}
	extras = feedback.WithRequireThreatModel(extras, data.PhaseRequireThreatModel)
	extras = feedback.WithReaderFacts(extras, readerFacts)
	rows := catalog.ProjectObligations(ctx, leaves, advanceWhenGateMet, extras)
	if len(rows) == 0 {
		return data
	}
	data.GateObligations = make([]prompts.GateObligation, len(rows))
	for i, row := range rows {
		data.GateObligations[i] = prompts.GateObligation(row).Clone()
	}
	return data
}

// ActiveWorkflowInjectToMap converts the DTO for pongo2 render.
func ActiveWorkflowInjectToMap(data ActiveWorkflowInjectData, hints *guidance.HintConfig, hintCodes []string) map[string]any {
	phaseRows := make([]map[string]any, len(data.Phases))
	for i, p := range data.Phases {
		phaseRows[i] = map[string]any{
			"id":         p.ID,
			"is_current": p.IsCurrent,
			"terminal":   p.Terminal,
		}
	}
	gateRows := make([]map[string]any, len(data.CurrentGates))
	for i, g := range data.CurrentGates {
		gateRows[i] = map[string]any{"id": g.ID, "satisfied": g.Satisfied, "unread": g.Unread}
	}
	m := map[string]any{
		"workflow_id":             data.WorkflowID,
		"workflow_version":        data.WorkflowVersion,
		"run_id":                  data.RunID,
		"run_status":              data.RunStatus,
		"report_document_enabled": data.ReportDocumentEnabled,
		"coverage_review":         data.CoverageReview,
		"report_rating":           reportRatingRow(data.ReportRating),
		"current_phase":           data.CurrentPhase,
		"complete_when":           data.CompleteWhen,
		"topology":                data.Topology,
		"topology_phase_id":       data.TopologyPhaseID,
		"host_starts_workers":     data.HostStartsWorkers,
		"waits_for_unread":        data.WaitsForUnread,
		"requires_isolation":      data.RequiresIsolation,
		"coordinator_brief":       data.CoordinatorBrief,
		"fanout_plan":             data.FanoutPlan,
		"failed_leaves":           data.FailedLeaves,
		"unsatisfied_gate_leaves": data.UnsatisfiedGateLeaves,
		"gate_obligations":        prompts.GateObligationRows(data.GateObligations),
		"allowed_agents":          data.AllowedAgents,
		"excluded_agents":         UnavailableAgentRows(data.ExcludedAgents),
		"files_only_agents":       FilesOnlyAgentNames(data.ExcludedAgents),
		"feedback_phases":         data.FeedbackPhases,
		"decision_phases":         data.DecisionPhases,
		"phases":                  phaseRows,
		"phase_index":             data.PhaseIndex,
		"phase_total":             data.PhaseTotal,
		"next_phase":              data.NextPhase,
		"current_phase_gates":     gateRows,
	}
	if data.BlueprintApproval != nil {
		m["blueprint_approval"] = map[string]any{
			"status":        data.BlueprintApproval.Status,
			"origin":        data.BlueprintApproval.Origin,
			"parent_run_id": data.BlueprintApproval.ParentRunID,
		}
	}
	if data.Request != nil {
		m["request"] = map[string]any{
			"status": data.Request.Status, "text": data.Request.Text,
			"source": data.Request.Source, "sequence": data.Request.Sequence,
		}
	}
	if data.PhaseExit != nil {
		pe := map[string]any{
			"kind":                 data.PhaseExit.Kind,
			"depth_param":          data.PhaseExit.DepthParam,
			"coordinator_advances": data.PhaseExit.CoordinatorAdvances,
			"advances_on_gates":    data.PhaseExit.AdvancesOnGates,
			"repeats":              data.PhaseExit.Repeats,
			"open_gates":           append([]string(nil), data.PhaseExit.OpenGates...),
			"dormant_gates":        append([]string(nil), data.PhaseExit.DormantGates...),
			"unread_gates":         append([]string(nil), data.PhaseExit.UnreadGates...),
			"complete_when":        data.PhaseExit.CompleteWhen,
			"verdict_outline":      data.PhaseExit.VerdictOutline,
			"review_loop_key":      data.PhaseExit.ReviewLoopKey,
			"review_loop_cap":      data.PhaseExit.ReviewLoopCap,
			"followup_attempts":    data.PhaseExit.FollowupAttempts,
			"review_work_ids":      data.PhaseExit.ReviewWorkIDs,
			"review_agents":        append([]string(nil), data.PhaseExit.ReviewAgents...),
			"human_approval":       data.PhaseExit.HumanApproval,
			"invoke_workflow_id":   data.PhaseExit.InvokeWorkflowID,
		}
		if len(data.PhaseExit.VerdictMembers) > 0 {
			members := make([]map[string]any, len(data.PhaseExit.VerdictMembers))
			for i, m := range data.PhaseExit.VerdictMembers {
				members[i] = map[string]any{
					"name": m.Name, "about": m.About, "indent": strings.Repeat("  ", m.Depth),
					"optional": m.Optional, "list": m.List, "values": m.Values, "limit": m.Limit,
				}
			}
			pe["verdict_members"] = members
		}
		if len(data.PhaseExit.ChoiceTransitions) > 0 {
			arms := make([]map[string]any, 0, len(data.PhaseExit.ChoiceTransitions))
			for _, arm := range data.PhaseExit.ChoiceTransitions {
				arms = append(arms, map[string]any{
					"id":                   arm.ID,
					"label":                arm.Label,
					"actors":               append([]string(nil), arm.Actors...),
					"coordinator_may_fire": arm.CoordinatorMayFire,
				})
			}
			pe["choice_transitions"] = arms
		}
		m["phase_exit"] = pe
	}
	if data.PendingFeedback != nil {
		m["pending_feedback"] = map[string]any{
			"phase_id": data.PendingFeedback.PhaseID,
			"prompt":   data.PendingFeedback.Prompt,
		}
	}
	if hints != nil && len(hintCodes) > 0 {
		m["workflow_hints"] = workflowHintViews(context.Background(), hints, hintCodes)
	}
	return m
}

func workflowHintViews(ctx context.Context, hints *guidance.HintConfig, codes []string) []map[string]any {
	views := make([]map[string]any, 0, len(codes))
	for _, code := range codes {
		entry, ok := hints.HintCodes[code]
		if !ok {
			continue
		}
		msg, _, fix := guidance.RenderHintFields(ctx, code, entry, nil, nil)
		if msg == "" {
			msg = strings.TrimSpace(entry.Message)
		}
		if fix == "" {
			fix = strings.TrimSpace(entry.Fix)
		}
		views = append(views, map[string]any{
			"code":    code,
			"message": msg,
			"fix":     fix,
		})
	}
	return views
}

func previewFeedbackPhaseIDs(phases []api.ComposeFeedbackPhase) []string {
	if len(phases) == 0 {
		return nil
	}
	limit := len(phases)
	if limit > maxPhaseIDPreview {
		limit = maxPhaseIDPreview
	}
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, phases[i].ID)
	}
	return out
}

func previewDecisionPhaseIDs(phases []api.ComposeDecisionPhase) []string {
	if len(phases) == 0 {
		return nil
	}
	limit := len(phases)
	if limit > maxPhaseIDPreview {
		limit = maxPhaseIDPreview
	}
	out := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, phases[i].ID)
	}
	return out
}

// String maps always marshal; encoding/json sorts keys for stable render/cache identity.
func reportRatingRow(r *ReportRatingView) map[string]any {
	if r == nil {
		return nil
	}
	return map[string]any{"question": r.Question, "levels": r.Levels, "dimensions": append([]string(nil), r.Dimensions...), "questions": r.Questions}
}

// WatchDelivery holds one request's reserved watch match batch.
type WatchDelivery struct {
	DeliveryID  string
	Destination WatchDestination
	Block       string
}
