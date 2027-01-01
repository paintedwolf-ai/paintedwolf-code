package promptrender

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/casegen"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/interactions"
)

// activeWorkflowCases renders inject.RenderActiveWorkflowInject on stock
// coordinators of active runs over the runtime facts the frame carries: the
// current phase's gate states and the leave recipe derived from them, its
// completion condition, data the run waits for, an inherited Blueprint approval
// (workflow.Approvals.InheritedApprovalSnapshot yields approved or invalid)
// a compose summary requiring isolation, choice transitions, a stamped fan-out
// plan and the gate catalog's obligations for open leaves.
func activeWorkflowCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	pairs, err := cachedCoordinatorPairs()
	if err != nil {
		return nil, err
	}
	reps := coordinatorRepsBy(pairs,
		func(cr coordRep) bool {
			return cr.state.TurnProfile.WorkflowActive || slices.Contains(cr.auth.Offered, "promote_overlay")
		},
		func(cr coordRep) string { return offers(cr.auth, "promote_overlay", "ask_user", "workflow_advance") })
	if len(reps) == 0 {
		return nil, fmt.Errorf("no stock coordinator on an active run")
	}
	gateStates := []string{"open", "failed", "satisfied", "dormant", "none", "open-two", "dormant-two", "failed-two", "failed-coordinator", "unread", "unread-two"}
	knobs := []casegen.Knob{
		repKnob([]string{"profile_has_promote_overlay", "profile_has_ask_user", "profile_has_workflow_advance", casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("gates", []string{"unsatisfied_gate_leaves", "failed_leaves", "current_phase_gates", "phase_exit.open_gates", "phase_exit.dormant_gates", "phase_exit.unread_gates"}, gateStates),
		indexKnob("complete_when", []string{"complete_when", "phase_exit.complete_when"}, []string{"none", "set"}),
		indexKnob("blueprint", []string{"blueprint_approval", "blueprint_approval.status == \"approved\""}, []string{"none", "approved", "invalid"}),
		indexKnob("isolation", []string{"requires_isolation"}, []string{"no", "yes"}),
		indexKnob("unread", []string{"waits_for_unread", "waits_for_unread == \"workers\""}, []string{"none", "run", "workers"}),
		indexKnob("request", []string{"request", "request.text", "request.source"}, []string{"none", "status", "text"}),
		indexKnob("roster", []string{"excluded_agents", "agent.code", "agent.declared_lanes"}, []string{"none", "web-off-coordinator", "no-workspace", "repo-empty", "lane-mismatch"}),
		indexKnob("feedback", []string{"pending_feedback", "pending_feedback.prompt"}, []string{"none", "open", "prompt"}),
		indexKnob("report", []string{"report_document_enabled", "report_rating"}, []string{"none", "unrated", "rated"}),
		indexKnob("advance", []string{"phase_exit.coordinator_advances"}, []string{"host", "coordinator"}),
		indexKnob("choice", []string{"phase_exit.choice_transitions", "arm.coordinator_may_fire"}, []string{"none", "human", "coordinator"}),
		indexKnob("repeats", []string{"phase_exit.repeats"}, []string{"no", "yes"}),
		indexKnob("fanout", []string{"fanout_plan"}, []string{"none", "stamped"}),
		indexKnob("obligations", []string{"gate_obligations", "o.required", "o.missing"}, []string{"none", "attached"}),
	}
	gateCfg, err := feedback.LoadGateFeedbackCatalogWithCatalog(e.s.Catalog)
	if err != nil {
		return nil, err
	}
	resolvers := map[int]func(string) (toolvocabtest.ActorAuthority, error){}
	return []guidanceCase{{
		unit: "guidance/active-workflow", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			row := inject.WorkflowPhaseRow{ID: "draft", Next: "review"}
			exit := &inject.PhaseExitView{Kind: "gates"}
			runCtx := api.CoordinatorRunContext{
				WorkflowID: "plan", WorkflowVersion: "1.0.0", RunID: "run-ct09", RunStatus: string(api.WorkflowRunStatusRunning),
				CurrentPhase: "draft", RequiresIsolation: knobValue[int](knobs, set, "isolation") == 1,
			}
			switch gateStates[knobValue[int](knobs, set, "gates")] {
			case "open":
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid"}}
				exit.OpenGates = []string{"plan_stub_valid"}
			case "failed":
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid"}}
				exit.OpenGates = []string{"plan_stub_valid"}
				runCtx.FailedLeaves = []string{"plan_stub_valid"}
			case "satisfied":
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid", Satisfied: true}}
			case "dormant":
				row.Gates = []inject.WorkflowGateState{{ID: "worker_cycle_ready", Dormant: true}}
				exit.DormantGates = []string{"worker_cycle_ready"}
			case "open-two":
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid"}, {ID: "hitl_consulted:intake"}}
				exit.OpenGates = []string{"plan_stub_valid", "hitl_consulted:intake"}
			case "failed-coordinator":
				if !slices.Contains(cr.auth.Offered, "workflow_advance") {
					return guidanceRender{}, nil
				}
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid"}}
				exit.OpenGates = []string{"plan_stub_valid"}
				runCtx.FailedLeaves = []string{"plan_stub_valid"}
				runCtx.AdvanceWhenGateMet, exit.CoordinatorAdvances = "coordinator", true
			case "failed-two":
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid"}, {ID: "hitl_consulted:intake"}}
				exit.OpenGates = []string{"plan_stub_valid", "hitl_consulted:intake"}
				runCtx.FailedLeaves = []string{"plan_stub_valid", "hitl_consulted:intake"}
			case "unread":
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid", Unread: true}}
				exit.UnreadGates = []string{"plan_stub_valid"}
			case "unread-two":
				row.Gates = []inject.WorkflowGateState{{ID: "plan_stub_valid", Unread: true}, {ID: "obligation_settled:scan", Unread: true}}
				exit.UnreadGates = []string{"plan_stub_valid", "obligation_settled:scan"}
			case "dormant-two":
				row.Gates = []inject.WorkflowGateState{{ID: "evidence_passed:plan_review", Dormant: true}, {ID: "evidence_passed:survey_claims", Dormant: true}}
				exit.DormantGates = []string{"evidence_passed:plan_review", "evidence_passed:survey_claims"}
			}
			if knobValue[int](knobs, set, "advance") == 1 {
				// The coordinator advances only where workflow_advance is offered
				// (compileRuntimeToolPlan promotes it for such a run).
				if !slices.Contains(cr.auth.Offered, "workflow_advance") {
					return guidanceRender{}, nil
				}
				runCtx.AdvanceWhenGateMet, exit.CoordinatorAdvances = "coordinator", true
			}
			if knobValue[int](knobs, set, "repeats") == 1 {
				row.Next, exit.Repeats = row.ID, true
			}
			if knobValue[int](knobs, set, "complete_when") == 1 {
				row.CompleteWhen, exit.CompleteWhen = "draft ready", "draft ready"
			}
			snap := inject.WorkflowRuntimeSnapshot{
				Phases:    []inject.WorkflowPhaseRow{row, {ID: "review", Terminal: true}},
				PhaseExit: exit,
			}
			snap.WaitsForUnread = []string{"", string(runstate.UnreadRun), string(runstate.UnreadWorkers)}[knobValue[int](knobs, set, "unread")]
			switch knobValue[int](knobs, set, "blueprint") {
			case 1:
				snap.BlueprintApproval = &inject.BlueprintApprovalView{Status: "approved", Origin: "inherited", ParentRunID: "run-parent"}
			case 2:
				snap.BlueprintApproval = &inject.BlueprintApprovalView{Status: "invalid", Origin: "inherited", ParentRunID: "run-parent"}
			}
			switch knobValue[int](knobs, set, "request") {
			case 1:
				runCtx.Request = &api.WorkflowRequestState{Status: "active", Sequence: 1}
			case 2:
				runCtx.Request = &api.WorkflowRequestState{Status: "active", Text: "Draft the plan", Source: "user", Sequence: 1}
			}
			var roster *inject.AgentRoster
			// Each arm resolves through ResolveAgentRoster so every exclusion
			// code in active-workflow.md renders from the real producer.
			switch knobValue[int](knobs, set, "roster") {
			case 1:
				r := inject.ResolveAgentRoster(cr.state.TurnProfile.SurfaceID, []string{"skeptic", "web-researcher", "coordinator"}, cr.state.RootCount, false, false)
				roster = &r
			case 2:
				r := inject.ResolveAgentRoster(cr.state.TurnProfile.SurfaceID, []string{"implementer", "web-researcher"}, 0, false, true)
				roster = &r
			case 3:
				r := inject.ResolveAgentRoster(cr.state.TurnProfile.SurfaceID, []string{"implementer", "repo-researcher"}, 1, true, true)
				roster = &r
			case 4:
				r := inject.ResolveAgentRoster(spawn.SurfaceImplementDispatch, []string{"implementer", "plan-writer"}, 1, false, true)
				roster = &r
			}
			switch knobValue[int](knobs, set, "feedback") {
			case 1:
				runCtx.PendingFeedback = &api.PendingFeedback{PhaseID: "draft"}
			case 2:
				runCtx.PendingFeedback = &api.PendingFeedback{PhaseID: "draft", Prompt: "Which scope first?"}
			}
			switch knobValue[int](knobs, set, "report") {
			case 1:
				snap.ReportDocumentEnabled = true
			case 2:
				snap.ReportDocumentEnabled = true
				snap.ReportRating = &inject.ReportRatingView{Question: "Overall risk?", Levels: "high, low", Dimensions: []string{"auth", "crypto"}, Questions: "auth: high|low"}
			}
			// Manifest transitions declare their actors (human, coordinator);
			// the coordinator may fire an arm that names it.
			switch knobValue[int](knobs, set, "choice") {
			case 1:
				exit.ChoiceTransitions = []inject.PhaseExitChoiceArm{{ID: "revise", Label: "Send back for revision", Actors: []string{"human"}}}
			case 2:
				if !slices.Contains(cr.auth.Offered, "workflow_transition") {
					return guidanceRender{}, nil
				}
				exit.ChoiceTransitions = []inject.PhaseExitChoiceArm{{ID: "revise", Label: "Send back for revision", Actors: []string{"coordinator", "human"}, CoordinatorMayFire: true}}
			}
			if knobValue[int](knobs, set, "fanout") == 1 {
				// A stamped plan renders where the phase dispatches workers.
				if !slices.Contains(cr.auth.Offered, "task") || !slices.Contains(cr.auth.Offered, "wait") {
					return guidanceRender{}, nil
				}
				snap.FanoutPlan = "- leg-1: security-reviewer on the HTTP entry points"
			}
			var gates *feedback.GateFeedbackCatalog
			if knobValue[int](knobs, set, "obligations") == 1 {
				gates = gateCfg
			}
			idx := knobValue[int](knobs, set, "rep")
			resolve, ok := resolvers[idx]
			if !ok {
				var err error
				if resolve, err = CoordinatorNamedAgentResolver(ctx, e.s, cr.state); err != nil {
					return guidanceRender{}, err
				}
				resolvers[idx] = resolve
			}
			block, err := inject.RenderActiveWorkflowInject(ctx, e.inj, cr.auth.Reader, "sess-wf-ct09", inject.CoordinatorTurnFrame{RunContext: runCtx, Roster: roster, Runtime: snap}, nil, nil, gates)
			if err != nil {
				return guidanceRender{}, err
			}
			r := coordinatorRender(block, cr)
			r.resolveNamed = resolve
			return r, nil
		},
	}}, nil
}

// securityPhaseKickCases renders the security survey's phase-entry kicks on
// the stock recipients bound to their phases, over the review verdicts the
// run records per review-loop evidence key (runstate.StampReviewVerdict): none,
// either key alone, or both.
func securityPhaseKickCases(ctx context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	wfReg, err := workflowdef.RegistryFromDirs("")
	if err != nil {
		return nil, err
	}
	anchorReg, err := e.anchorRegistry()
	if err != nil {
		return nil, err
	}
	pairs, err := cachedCoordinatorPairs()
	if err != nil {
		return nil, err
	}
	byBinding := boundRecipients(pairs)
	kicks := []string{"coordinator-security-challenge", "coordinator-security-synthesis"}
	recipients := map[string][]coordRep{}
	for _, key := range sortedKeys(wfReg.All()) {
		m := wfReg.All()[key]
		for _, p := range m.PhaseDefs {
			b, err := hoststate.BindPhase(m, p)
			if err != nil {
				return nil, err
			}
			for _, ev := range phaseEvents(ctx, m, p, b, anchorReg) {
				if slices.Contains(kicks, ev.render) {
					recipients[ev.render] = append(recipients[ev.render], byBinding[b.Key()]...)
				}
			}
		}
	}
	verdicts := []string{"both", "claims", "challenged", "none"}
	claims := map[string]any{"threat_model": "Untrusted HTTP input", "claims": "- claim-1: validated"}
	challenged := map[string]any{"challenges": "- claim-1: survives"}
	var out []guidanceCase
	for _, kick := range kicks {
		reps := recipients[kick]
		if len(reps) == 0 {
			continue
		}
		knobs := []casegen.Knob{
			repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID }),
			indexKnob("verdicts", []string{"review_verdict", "review_verdict.survey_claims", "review_verdict.survey_challenged"}, verdicts),
		}
		out = append(out, guidanceCase{
			unit: "guidance/" + kick, recipient: interactions.RecipientCoordinator, knobs: knobs,
			render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
				cr := reps[knobValue[int](knobs, set, "rep")]
				data := maps.Clone(phaseKickVariants(ctx)[0])
				if _, has := data["evidence_digest"]; has && !cr.auth.Reader.Mints()["read"] {
					data["evidence_digest"] = restrictedConsumerEvidenceDigest
				}
				delete(data, "review_verdict")
				switch verdicts[knobValue[int](knobs, set, "verdicts")] {
				case "both":
					data["review_verdict"] = map[string]any{"survey_claims": claims, "survey_challenged": challenged}
				case "claims":
					data["review_verdict"] = map[string]any{"survey_claims": claims}
				case "challenged":
					data["review_verdict"] = map[string]any{"survey_challenged": challenged}
				}
				if err := prompts.MergeCoordinatorKickVarsForTools(data, cr.auth.Reader); err != nil {
					return guidanceRender{}, err
				}
				text, err := e.s.Engine().RenderKick(ctx, cr.auth.Reader, kick, data)
				if err != nil {
					return guidanceRender{}, err
				}
				return coordinatorRender(text, cr), nil
			},
		})
	}
	return out, nil
}

// workerRoundNoticeCases queue a round notice on kick.KickEngine with the
// measurements worker.quietRoundFacts and the consumption notice produce,
// and render it on stock coordinators through RenderPendingNudge.
func workerRoundNoticeCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := coordinatorRepsBy(e.cReps, func(coordRep) bool { return true },
		func(cr coordRep) string {
			return offers(cr.auth, "pack_board", "worker_history", "read_findings", "wait", "worker_cancel")
		})
	inFlight := []string{kick.RoundInFlightModelCall, kick.RoundInFlightQueued, kick.RoundInFlightTools}
	knobs := []casegen.Knob{
		repKnob([]string{"profile_has_pack_board", "profile_has_worker_history", "profile_has_read_findings", "profile_has_wait", "profile_has_worker_cancel"}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("worker", []string{"worker"}, []string{"named", "unnamed"}),
		indexKnob("round", []string{"round_ordinal"}, []string{"second", "none"}),
		indexKnob("work", []string{"workflow_work_id"}, []string{"bound", "none"}),
		indexKnob("tokens", []string{"tokens"}, []string{"measured", "none"}),
		indexKnob("spend", []string{"spend_under_cent", "estimated_spend_usd"}, []string{"unpriced", "under-cent", "priced"}),
		indexKnob("in_flight", []string{"in_flight"}, inFlight),
		indexKnob("tools", []string{"tools", "tools_minutes"}, []string{"named", "none"}),
		indexKnob("latest", []string{"latest_message_seq"}, []string{"none", "message"}),
	}
	// One case per notice kind: each kind renders its own arm.
	var out []guidanceCase
	for _, kind := range []string{kick.RoundNoticeConsumption, kick.RoundNoticeQuiet} {
		out = append(out, guidanceCase{
			unit: "guidance/coordinator-worker-round-notice", recipient: interactions.RecipientCoordinator, knobs: knobs,
			render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
				cr := reps[knobValue[int](knobs, set, "rep")]
				facts := kick.WorkerRoundNoticeFacts{
					JobID: "job-1", AgentType: "implementer", Kind: kind,
					ModelCalls: 12, QuietFor: 9 * time.Minute, InFlight: inFlight[knobValue[int](knobs, set, "in_flight")],
				}
				if knobValue[int](knobs, set, "worker") == 0 {
					facts.Worker = "impl-1"
				}
				if knobValue[int](knobs, set, "round") == 0 {
					facts.RoundOrdinal = 2
				}
				if knobValue[int](knobs, set, "work") == 0 {
					facts.WorkflowWorkID = "work-1"
				}
				if knobValue[int](knobs, set, "tokens") == 0 {
					facts.Tokens = 4200
				}
				switch knobValue[int](knobs, set, "spend") {
				case 1:
					facts.SpendPriced, facts.SpendNanoUSD = true, 4_000_000
				case 2:
					facts.SpendPriced, facts.SpendNanoUSD = true, 40_000_000
				}
				if facts.InFlight == kick.RoundInFlightTools {
					facts.ToolCalls, facts.ToolsDone = 3, 1
					// kickOccurrenceProducible: named tools come from the recipient's own.
					if knobValue[int](knobs, set, "tools") == 0 && slices.Contains(cr.auth.Offered, "command") {
						facts.Tools, facts.ToolsFor = []string{"command"}, 3*time.Minute
					}
				}
				if knobValue[int](knobs, set, "latest") == 1 {
					facts.LatestMessageSeq = 4
				}
				engine := &kick.KickEngine{}
				engine.SetPromptEngine(e.s.Engine())
				engine.QueueDeferred("sess-notice", "coordinator-worker-round-notice", kick.WithWorkerRoundNotice(facts))
				engine.TakePendingKickIDUnless("sess-notice", nil)
				text, _, _, err := engine.RenderPendingNudge(ctx, "sess-notice", kick.CoordinatorKickRenderContext{Reader: cr.auth.Reader})
				if err != nil {
					return guidanceRender{}, err
				}
				return coordinatorRender(text, cr), nil
			},
		})
	}
	return out, nil
}

// workerResultDispositions are the standings workerroster.Source.ResultNotice reports.
var workerResultDispositions = []string{"none", "pending", "landed", "rejected", "shelved"}

// workerTaskFinishedCases queue the worker-finished kick with the result
// notice workerroster.Source.ResultNotice describes: the worker and its leg
// status, the result handle when the round named one, the changed paths
// (bounded, with an omitted count) and the instructions the round never
// received. They render on stock coordinators through RenderPendingNudge and
// RenderPendingNudgeParts.
func workerTaskFinishedCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	// A device-owned coordinator profile keeps every stock pack, so its
	// readers receive this kick too. Preserve offered vs requestable vs
	// unavailable distinctions for every gated tool on the surface.
	reps := catalogRepsBy(e.cReps, func(cr coordRep) string {
		return toolReachKey(cr.auth, "promote_overlay", "instruct_worker", "preview_overlay", "worker_history", "update_progress", "wait", "answer_decision", "task")
	})
	knobs := []casegen.Knob{
		repKnob([]string{
			"profile_has_promote_overlay", "profile_has_instruct_worker", "profile_can_request.instruct_worker",
			"profile_has_preview_overlay", "profile_has_worker_history", "profile_can_request.worker_history",
			"profile_has_update_progress", "profile_has_wait", "profile_can_request.wait",
			"profile_has_answer_decision", "profile_can_request.answer_decision",
			"profile_has_task", "profile_can_request.task", casegen.AnyFact,
		}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("handle", []string{"worker_result.result_handle"}, []string{"named", "none"}),
		indexKnob("disposition", []string{"worker_result.disposition"}, workerResultDispositions),
		indexKnob("acknowledged", []string{"worker_result.acknowledged"}, []string{"open", "acknowledged"}),
		// A round can stop with work left and changes waiting to land.
		indexKnob("report", []string{"worker_result.leg_status", "worker_result.disposition"}, []string{"complete", "partial", "failed", "partial-pending"}),
		{Name: "work_returns", Facts: []string{"direct_work_returns"}, Values: []any{false, true}},
		{Name: "progress_open", Facts: []string{"progress_closure_armed"}, Values: []any{1, 0}},
		indexKnob("changed", []string{"worker_result.changed", "worker_result.changed_omitted"}, []string{"bounded", "shown", "none"}),
		// The roster counts results awaiting landing and partial reports
		// independently (guidancedelivery.kickRenderContext). One knob covers
		// all four combinations so sweepSettings witnesses both together.
		indexKnob("roster", []string{"pending_overlays", "partial_workers"}, []string{"none", "pending", "partial", "both"}),
		// Coupled wait-resumption states: active siblings and open worker
		// decisions each pair with an interrupted wait lease independently.
		indexKnob("wait_resume", []string{"siblings_in_flight", "can_resume_wait", "last_worker_decision_request", "decision_pending"}, []string{"none", "siblings", "siblings-resume", "decision", "decision-resume"}),
		// Delivery mode exercises the unsplit path (RenderPendingNudge), the
		// split instruction/data path (RenderPendingNudgeParts), and a real
		// grouped-action suppression with data.
		indexKnob("delivery", []string{"split_parts", "suppress_group_action"}, []string{"unsplit", "split", "split-suppressed"}),
	}
	return []guidanceCase{{
		unit: "guidance/coordinator-worker-task-finished", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			notice := map[string]any{"worker": "impl-1", "changed": []string(nil), "changed_omitted": 0}
			if knobValue[int](knobs, set, "handle") == 0 {
				notice["result_handle"] = "res-1"
			}
			notice["disposition"] = workerResultDispositions[knobValue[int](knobs, set, "disposition")]
			notice["acknowledged"] = knobValue[int](knobs, set, "acknowledged") == 1
			report := knobValue[int](knobs, set, "report")
			notice["leg_status"] = []string{"complete", "partial", "failed", "partial"}[report]
			if report == 3 {
				notice["disposition"] = "pending"
			}
			switch knobValue[int](knobs, set, "changed") {
			case 0:
				notice["changed"], notice["changed_omitted"] = []string{"a.go", "b.go"}, 1
			case 1:
				notice["changed"] = []string{"a.go"}
			}
			var pending, partial int
			switch knobValue[int](knobs, set, "roster") {
			case 1:
				pending = 1
			case 2:
				partial = 1
			case 3:
				pending, partial = 1, 1
			}
			var workersInFlight int
			var canResumeWait, decisionPending bool
			opts := []kick.KickOption{kick.WithVars(map[string]any{"worker_result": notice})}
			switch knobValue[int](knobs, set, "wait_resume") {
			case 1:
				workersInFlight = 1
			case 2:
				workersInFlight, canResumeWait = 1, true
			case 3:
				decisionPending = true
				opts = append(opts, kick.WithWorkerDecisionRequest(api.WorkerDecisionRequest{
					Question: "Use v2?", Options: []string{"yes", "no"}, BlockerClass: api.WorkerBlockerDecision,
				}, "impl-1"))
			case 4:
				decisionPending, canResumeWait = true, true
				opts = append(opts, kick.WithWorkerDecisionRequest(api.WorkerDecisionRequest{
					Question: "Use v2?", Options: []string{"yes", "no"}, BlockerClass: api.WorkerBlockerDecision,
				}, "impl-1"))
			}
			delivery := knobValue[int](knobs, set, "delivery")
			suppress := delivery == 2
			// Unresolved decisions are never suppressed by sibling kicks.
			if suppress && decisionPending {
				return guidanceRender{}, nil
			}
			engine := &kick.KickEngine{}
			engine.SetPromptEngine(e.s.Engine())
			engine.QueueDeferred("sess-finished", "coordinator-worker-task-finished", opts...)
			engine.TakePendingKickIDUnless("sess-finished", nil)
			rc := kick.CoordinatorKickRenderContext{
				Reader: cr.auth.Reader, WorkersInFlight: workersInFlight, PendingOverlays: pending, PartialWorkers: partial,
				DecisionPending: decisionPending, CanResumeWait: canResumeWait, SuppressGroupAction: suppress,
				ProgressClosureArmed: true, ProgressOpenItems: knobValue[int](knobs, set, "progress_open"),
				DirectWorkReturns: knobValue[bool](knobs, set, "work_returns"),
			}
			if delivery == 0 {
				text, _, _, err := engine.RenderPendingNudge(ctx, "sess-finished", rc)
				if err != nil {
					return guidanceRender{}, err
				}
				return coordinatorRender(text, cr), nil
			}
			rendered, _, _, err := engine.RenderPendingNudgeParts(ctx, "sess-finished", rc)
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(rendered.Text, cr), nil
		},
	}}, nil
}

// scheduledWakeCases queue the timer-wake kick on kick.KickEngine and render
// it with the live roster facts the turn passes: results awaiting landing and
// the batch phase.
func scheduledWakeCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := coordinatorRepsBy(e.cReps, func(coordRep) bool { return true },
		func(cr coordRep) string { return offers(cr.auth, "preview_overlay") })
	knobs := []casegen.Knob{
		repKnob([]string{"profile_has_preview_overlay"}, len(reps), func(i int) string { return reps[i].state.ID }),
		{Name: "pending", Facts: []string{"pending_overlays"}, Values: []any{0, 1, 2}},
		{Name: "batch", Facts: []string{"batch_phase"}, Values: []any{"", "closed"}, Labels: []string{"open", "closed"}},
	}
	return []guidanceCase{{
		unit: "guidance/coordinator-scheduled", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			engine := &kick.KickEngine{}
			engine.SetPromptEngine(e.s.Engine())
			engine.QueueDeferred("sess-wake", "coordinator-scheduled")
			engine.TakePendingKickIDUnless("sess-wake", nil)
			text, _, _, err := engine.RenderPendingNudge(ctx, "sess-wake", kick.CoordinatorKickRenderContext{
				Reader: cr.auth.Reader, PendingOverlays: knobValue[int](knobs, set, "pending"), BatchPhase: knobValue[string](knobs, set, "batch"),
			})
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(text, cr), nil
		},
	}}, nil
}

// skillProcedureCases render inject.RenderSkillProcedureBlock for a preload
// the turn's opening decision selected (no trigger tool) and one a loadable
// tool's first call selected.
func skillProcedureCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := coordinatorRepsBy(e.cReps, func(coordRep) bool { return true },
		func(cr coordRep) string { return offers(cr.auth, "skills_read", "command") })
	knobs := []casegen.Knob{
		repKnob([]string{casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("trigger", []string{"trigger_tool"}, []string{"tool", "decision"}),
		indexKnob("resources", []string{"skill_resources"}, []string{"none", "one", "two"}),
	}
	return []guidanceCase{{
		unit: "guidance/skill-procedure", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			preload := turnload.SkillPreload{Name: "verify-a-change", Body: "Run the declared project check after each change.",
				Resources: []string{"references/checks.md", "references/evidence.md"}[:knobValue[int](knobs, set, "resources")]}
			if knobValue[int](knobs, set, "trigger") == 0 {
				// The trigger is one of the recipient's own tools.
				if len(cr.auth.Offered) == 0 {
					return guidanceRender{}, nil
				}
				preload.Tool = cr.auth.Offered[0]
			}
			text, err := inject.RenderSkillProcedureBlock(ctx, e.inj, cr.auth.Reader, "sess-skill-ct09", prompts.CoordinatorProfileID, preload)
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(text, cr), nil
		},
	}}, nil
}

// citationGroundingCases render the coordinator citation-repair kick with the
// observed-evidence report guidance.GroundingHintData builds through
// guidance.FormatOffenderReport: each list absent, within the display cap, or
// beyond it. Handles are ones the recipient mints.
func citationGroundingCases(_ context.Context, e *guidanceCaseEnv) ([]guidanceCase, error) {
	reps := coordinatorRepsBy(e.cReps, func(cr coordRep) bool { return cr.auth.Reader.Mints()["read"] },
		func(cr coordRep) string {
			return offers(cr.auth, "recall") + fmt.Sprint(cr.auth.Reader.Facts()["session_records"])
		})
	sizes := []int{1, 0, guidance.MaxOffenderDisplay + 2}
	sizeLabels := []string{"one", "none", "over-cap"}
	knobs := []casegen.Knob{
		repKnob([]string{"session_records", "profile_has_recall", casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("handles", []string{"observed_handles_sample", "observed_handles_omitted"}, sizeLabels),
		indexKnob("paths", []string{"observed_paths_sample", "observed_paths_omitted"}, sizeLabels),
		indexKnob("urls", []string{"observed_urls_sample", "observed_urls_omitted"}, sizeLabels),
	}
	list := func(n int, item func(int) string) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = item(i + 1)
		}
		return out
	}
	return []guidanceCase{{
		unit: "guidance/coordinator-citation-grounding", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			data := guidance.OffenderHintData([]string{"ungrounded-claim"})
			for _, part := range []struct {
				knob, key string
				item      func(int) string
			}{
				{"handles", "observed_handles", func(i int) string { return fmt.Sprintf("read#%d", i) }},
				{"paths", "observed_paths", func(i int) string { return fmt.Sprintf("src/file%d.go", i) }},
				{"urls", "observed_urls", func(i int) string { return fmt.Sprintf("https://example.test/page%d", i) }},
			} {
				report := guidance.FormatOffenderReport(list(sizes[knobValue[int](knobs, set, part.knob)], part.item))
				data[part.key+"_count"], data[part.key+"_sample"], data[part.key+"_omitted"] = report.Count, report.Sample, report.Omitted
			}
			data["source_needed"], data["citation_directive"] = true, "c1"
			if sizes[knobValue[int](knobs, set, "urls")] > 0 {
				data["link_directive"], data["link_directive_url"] = "c2", "https://example.test/page1"
			}
			if err := prompts.MergeCoordinatorKickVarsForTools(data, cr.auth.Reader); err != nil {
				return guidanceRender{}, err
			}
			text, err := e.s.Engine().RenderKick(ctx, cr.auth.Reader, "coordinator-citation-grounding", data)
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(text, cr), nil
		},
	}, citationRepairOfferCase(reps)}, nil
}

// citationRepairOfferCase crosses what each rejected reference is with the pages
// observed, with why the last reply changed nothing and, for a first attempt, with a
// kept answer shown in part. Together they decide which answers the text may offer.
func citationRepairOfferCase(reps []coordRep) guidanceCase {
	const reportFence = "```json\n{\"findings\": [{\"id\": \"f1\", \"title\": \"Timeout\", \"where\": [{\"path\": \"gone.go\", \"line\": 7}]}]}\n```"
	targets := []struct{ label, markdown string }{
		{"unknown-path", "The timeout moved [gone.go:42]."},
		{"lines-not-shown", "The timeout moved [src/a.go:42]."},
		{"several-paths", "The timeout moved [b.go:3]."},
		{"wrong-excerpt", `The timeout moved [read#1:3 "other text"].`},
		{"address", "See https://example.test/unseen."},
		{"labelled-link", "Per [the guide](https://example.test/unseen)."},
		{"lines-and-address", "The timeout moved [src/a.go:42]. See https://example.test/unseen."},
		{"path-and-address", "The timeout moved [gone.go:42]. See https://example.test/unseen."},
		{"damaged-source", `The timeout moved [read#4:3 "moved"].`},
		{"worker-output", "The timeout moved [leg-a:command#1:42]."},
		{"report-where", "The timeout moved [read#1].\n\n" + reportFence},
		{"report-where-and-path", "The timeout moved [gone.go:42].\n\n" + reportFence},
	}
	pages := []struct{ label, url string }{
		{"no-page", ""}, {"observed-page", "https://example.test/seen"}, {"this-machine", "http://localhost:8080/"}, {"project-capture", egress.StaticCaptureOrigin},
	}
	replies := []guidance.RepairDefect{
		{},
		{Reason: guidance.RepairUnknownTarget, Target: "c9", Value: "read#1"},
		{Reason: guidance.RepairStaleTarget, Target: "c9", Value: "read#1"},
		{Reason: guidance.RepairDuplicateTarget, Target: "c1", Value: "read#1"},
		{Reason: guidance.RepairWrongKind, Target: "c1", Value: "https://example.test/seen"},
		{Reason: guidance.RepairCitationBag},
		{Reason: guidance.RepairOutsideCycle, Target: "c1", Value: "read#1"},
		{Reason: guidance.RepairNothingObserved},
		{Reason: guidance.RepairMoreOpen},
		{Reason: guidance.RepairMalformed, Value: "[cite: c1 =>]"},
	}
	type offer struct {
		markdown, page string
		reply          guidance.RepairDefect
		tools, cut     bool
	}
	// The sweep moves one input at a time, and these decide the text together.
	var offers []offer
	var labels []string
	for _, target := range targets {
		for _, page := range pages {
			for _, reply := range replies {
				for _, tools := range []bool{true, false} {
					for _, cut := range []bool{false, true} {
						if cut && reply.Reason != "" {
							continue
						}
						offers = append(offers, offer{target.markdown, page.url, reply, tools, cut})
						labels = append(labels, fmt.Sprintf("%s/%s/reply=%s/tools=%t/cut=%t", target.label, page.label, reply.Reason, tools, cut))
					}
				}
			}
		}
	}
	knobs := []casegen.Knob{
		repKnob([]string{"session_records", "profile_has_recall", casegen.AnyFact}, len(reps), func(i int) string { return reps[i].state.ID }),
		indexKnob("offer", []string{
			"repair_targets", "target.web_link", "target.address", "target.use", "target.candidates", "target.defect", "citation_directive", "link_directive",
			"link_directive_url", "observed_urls_sample", "source_needed", "repair_observations", "drafted_synthesis", "refused_repairs", "refused.reason",
			"target.body_unavailable", "target.worker_output", "document_citation_targets", "retained_document", "resume_work_allowed", "retained_answer_cut",
		}, labels),
	}
	return guidanceCase{
		unit: "guidance/coordinator-citation-grounding", recipient: interactions.RecipientCoordinator, knobs: knobs,
		render: func(ctx context.Context, e *guidanceCaseEnv, set casegen.Setting) (guidanceRender, error) {
			cr := reps[knobValue[int](knobs, set, "rep")]
			chosen := offers[knobValue[int](knobs, set, "offer")]
			var records []evidence.Record
			for i, path := range []string{"src/a.go", "one/b.go", "two/b.go", "src/damaged.go"} {
				records = append(records, evidence.Record{Handle: fmt.Sprintf("read#%d", i+1), Kind: "read", Shape: evidence.ShapeFileRegion, Path: path, Body: []string{"3|moved"}, LineRanges: []evidence.LineRange{{Start: 3, End: 3}}})
			}
			records = append(records, evidence.Record{Handle: "leg-a:command#1", Kind: "command", Shape: evidence.ShapeOpaque, Body: []string{"moved"}})
			if chosen.page != "" {
				records = append(records, evidence.Record{Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, URL: chosen.page})
			}
			ev := guidance.CloseoutEvidence{Ledger: evidence.AssembleLedgerWithUnavailable(records, map[string]struct{}{"read#4": {}})}
			var roots evidence.CitationRoots
			draft := guidance.ReadCloseoutReport(chosen.markdown, guidance.RetainedCloseout{}, true, guidance.DraftParseOptions(roots, ev.Ledger), nil).Draft
			resolved := guidance.ResolveDraftCitations(roots, "implement_investigate", draft, ev, nil)
			eval := guidance.EvaluateDraftCitations(draft, resolved)
			data := guidance.CloseoutRepairHintData(roots, draft, resolved, ev, eval.Offenders)
			if chosen.reply.Reason != "" {
				maps.Copy(data, guidance.CitationRepairRefusalData([]guidance.RepairDefect{chosen.reply}))
			}
			data["drafted_synthesis"] = draft.Synthesis
			data["retained_answer_cut"] = chosen.cut
			data["resume_work_allowed"] = chosen.tools
			data["attempt"], data["max_attempts"] = 1, 3
			if err := prompts.MergeCoordinatorKickVarsForTools(data, cr.auth.Reader); err != nil {
				return guidanceRender{}, err
			}
			text, err := e.s.Engine().RenderKick(ctx, cr.auth.Reader, "coordinator-citation-grounding", data)
			if err != nil {
				return guidanceRender{}, err
			}
			return coordinatorRender(text, cr), nil
		},
	}
}
