package promptrender

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
	"github.com/lycaon/lycaon/internal/workerrecords"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func renderActiveWorkflowInjectVariants(
	ctx context.Context,
	s *Stock,
	injRenderer *prompts.InjectRenderer,
	cReps []coordRep,
	resolver *namedWorkerResolver,
	sum *CartesianSummary,
) error {
	gateCfg, err := feedback.LoadGateFeedbackCatalogWithCatalog(s.Catalog)
	if err != nil {
		return err
	}
	hintCfg := &guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{
		"WORKFLOW_GATE_UNMET": {Message: "Gate pending.", Fix: "Complete open obligations."},
		"INFO_ONLY":           {Message: "Note only.", Fix: ""},
	}}
	frames := activeWorkflowFrames()
	for _, i := range distinctReaderIndexes(len(cReps), func(i int) prompts.Reader { return cReps[i].auth.Reader }) {
		cr := cReps[i]
		if !cr.state.TurnProfile.WorkflowActive {
			continue
		}
		resolveNamed := resolver.forCoordinatorState(cr.state)
		for fIdx, fr := range frames {
			var codes []string
			if fIdx == 0 {
				codes = []string{"WORKFLOW_GATE_UNMET", "INFO_ONLY"}
			}
			if !workflowFrameCompatibleWithAuthority(fr, cr.auth) {
				continue
			}
			block, rErr := inject.RenderActiveWorkflowInject(ctx, injRenderer, cr.auth.Reader, "sess-wf", fr, hintCfg, codes, gateCfg)
			if rErr != nil {
				return rErr
			}
			sum.InjectAndGuidanceCount++
			if block != "" {
				viols := checkClaimsOnce(s, fmt.Sprintf("inject/active-workflow[%d] (%s)", fIdx, cr.state.ID), block, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
				sum.Violations = append(sum.Violations, viols...)
			}
		}
	}
	wfReg, err := workflowdef.RegistryFromDirs("")
	if err != nil {
		return err
	}
	pairs, err := cachedCoordinatorPairs()
	if err != nil {
		return err
	}
	byBinding := boundRecipients(pairs)
	for _, key := range sortedKeys(wfReg.All()) {
		m := wfReg.All()[key]
		var rows []inject.WorkflowPhaseRow
		for _, p := range m.PhaseDefs {
			rows = append(rows, inject.WorkflowPhaseRow{ID: p.ID, CompleteWhen: p.CompleteWhen, Next: p.Next, Terminal: p.Terminal})
		}
		for _, p := range m.PhaseDefs {
			b, bErr := hoststate.BindPhase(m, p)
			if bErr != nil {
				return bErr
			}
			exit := workflowpresentation.ProjectPhaseExit(m, p, nil, nil).InjectView()
			for _, cr := range byBinding[b.Key()] {
				runCtx := cr.state.RunContext
				runCtx.WorkflowID, runCtx.WorkflowVersion, runCtx.CurrentPhase = m.ID, m.Version, p.ID
				runCtx.RunStatus = string(api.WorkflowRunStatusRunning)
				fr := inject.CoordinatorTurnFrame{
					RunContext: runCtx,
					Runtime:    inject.WorkflowRuntimeSnapshot{Phases: rows, PhaseExit: exit},
				}
				block, rErr := inject.RenderActiveWorkflowInject(ctx, injRenderer, cr.auth.Reader, "sess-wf-cat", fr, nil, nil, gateCfg)
				if rErr != nil {
					return rErr
				}
				sum.InjectAndGuidanceCount++
				resolveNamed := resolver.forCoordinatorState(cr.state)
				viols := checkClaimsOnce(s, fmt.Sprintf("inject/active-workflow/%s/%s (%s)", m.ID, p.ID, cr.state.ID), block, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
				sum.Violations = append(sum.Violations, viols...)
			}
		}
	}
	return renderWorkflowFramesOnBoundSurfaces(ctx, s, injRenderer, wfReg, cReps, gateCfg, hintCfg, resolver, sum)
}

func workflowFrameCompatibleWithAuthority(fr inject.CoordinatorTurnFrame, auth hoststate.TurnAuthority) bool {
	pe := fr.Runtime.PhaseExit
	if pe == nil {
		return true
	}
	if pe.Kind == "review_loop" && !auth.Reader.CanChangeRecord(runrows.GiveVerdict) {
		return false
	}
	if pe.CoordinatorAdvances && !auth.Reader.CanChangeRecord(runrows.LeavePhase) {
		return false
	}
	for _, arm := range pe.ChoiceTransitions {
		if arm.CoordinatorMayFire && !auth.Reader.CanChangeRecord(runrows.LeavePhase) {
			return false
		}
	}
	return true
}

// renderWorkflowFramesOnBoundSurfaces renders each runtime frame on every
// coordinator recipient of the surface its shipped workflow binds to the
// frame's phase.
func renderWorkflowFramesOnBoundSurfaces(
	ctx context.Context,
	s *Stock,
	injRenderer *prompts.InjectRenderer,
	wfReg *workflowdef.Registry,
	cReps []coordRep,
	gateCfg *feedback.GateFeedbackCatalog,
	hintCfg *guidance.HintConfig,
	resolver *namedWorkerResolver,
	sum *CartesianSummary,
) error {
	boundSurface := func(workflowID, phaseID string) string {
		for _, m := range wfReg.All() {
			if m.ID != workflowID {
				continue
			}
			for _, p := range m.PhaseDefs {
				if p.ID == phaseID {
					return p.CoordinatorSurface
				}
			}
		}
		return ""
	}
	for i, fr := range activeWorkflowFrames() {
		surfID := boundSurface(fr.RunContext.WorkflowID, fr.RunContext.CurrentPhase)
		if surfID == "" {
			continue
		}
		var codes []string
		if i == 0 {
			codes = []string{"WORKFLOW_GATE_UNMET", "INFO_ONLY"}
		}
		for _, cr := range cReps {
			if cr.state.TurnProfile.SurfaceID != surfID || !workflowFrameCompatibleWithAuthority(fr, cr.auth) {
				continue
			}
			block, err := inject.RenderActiveWorkflowInject(ctx, injRenderer, cr.auth.Reader, "sess-wf-bound", fr, hintCfg, codes, gateCfg)
			if err != nil {
				return err
			}
			sum.InjectAndGuidanceCount++
			resolveNamed := resolver.forCoordinatorState(cr.state)
			viols := checkClaimsOnce(s, fmt.Sprintf("inject/active-workflow-bound[%d] (%s)", i, cr.state.ID), block, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, resolveNamed, true)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	return nil
}

func activeWorkflowFrames() []inject.CoordinatorTurnFrame {
	return []inject.CoordinatorTurnFrame{
		{
			Roster: &inject.AgentRoster{
				Effective: []string{"skeptic", "code-reviewer"},
				Excluded: []inject.ExcludedAgent{{
					Name: "implementer",
					Code: policycode.SessionAskModeActive,
				}},
			},
			RunContext: api.CoordinatorRunContext{
				WorkflowID: "security-survey", WorkflowVersion: "3.0.0", RunID: "run-1", RunStatus: "running",
				CurrentPhase: "challenge", RequiresIsolation: true, CoordinatorBrief: "Verify claims.",
				FailedLeaves:    []string{"evidence_passed:survey_challenged", "obligation_settled:scan"},
				PendingFeedback: &api.PendingFeedback{PhaseID: "challenge", Prompt: "Focus on auth?"},
				Request:         &api.WorkflowRequestState{Status: "active", Text: "Audit auth", Source: "user", Sequence: 1},
				FeedbackPhases:  []api.ComposeFeedbackPhase{{ID: "intake"}},
				DecisionPhases:  []api.ComposeDecisionPhase{{ID: "challenge"}},
			},
			Runtime: inject.WorkflowRuntimeSnapshot{
				ReportDocumentEnabled: true,
				CoverageReview:        "1 gap assessed",
				ReportRating:          &inject.ReportRatingView{Question: "Overall risk?", Levels: "high, low", Dimensions: []string{"auth", "crypto"}, Questions: "auth: high|low"},
				Topology:              "fanout",
				FanoutPlan:            "2 legs active",
				BlueprintApproval:     &inject.BlueprintApprovalView{Status: "approved", Origin: "human", ParentRunID: "parent-1"},
				Phases: []inject.WorkflowPhaseRow{
					{ID: "challenge", BindTopologyStage: "verify", Next: "synthesis", Gates: []inject.WorkflowGateState{
						{ID: "evidence_passed:survey_challenged", Satisfied: false},
						{ID: "obligation_settled:scan", Satisfied: true},
					}},
					{ID: "synthesis", Terminal: true},
				},
				PhaseExit: &inject.PhaseExitView{
					Kind: "review_loop", DepthParam: "thorough", CoordinatorAdvances: false,
					ReviewWorkIDs: map[string]string{"skeptic": "work-1"}, ReviewAgents: []string{"skeptic", "code-reviewer"},
					VerdictOutline: "{status: pass|fail}", ReviewLoopKey: "survey_challenged", ReviewLoopCap: 3, FollowupAttempts: 1,
				},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{
				WorkflowID: "plan", RunID: "run-2", RunStatus: "running", CurrentPhase: "draft",
				Request:         &api.WorkflowRequestState{Status: "active"},
				PendingFeedback: &api.PendingFeedback{PhaseID: "draft"},
			},
			Runtime: inject.WorkflowRuntimeSnapshot{
				ReportDocumentEnabled: true,
				BlueprintApproval:     &inject.BlueprintApprovalView{Status: "invalid"},
				Phases: []inject.WorkflowPhaseRow{
					{ID: "draft", Next: "approve", Gates: []inject.WorkflowGateState{
						{ID: "plan_stub_valid", Satisfied: false},
						{ID: "hitl_consulted:intake", Satisfied: false},
					}},
					{ID: "approve", Terminal: true},
				},
				PhaseExit: &inject.PhaseExitView{
					Kind: "gates", CoordinatorAdvances: true,
					OpenGates:    []string{"plan_stub_valid", "hitl_consulted:intake"},
					DormantGates: []string{"evidence_passed:plan", "evidence_passed:review"},
					UnreadGates:  []string{"hitl_consulted:plan", "hitl_consulted:review"},
					ChoiceTransitions: []inject.PhaseExitChoiceArm{
						{ID: "revise", Label: "Revise", Actors: []string{"coordinator", "human"}, CoordinatorMayFire: true},
						{ID: "park", Label: "Park", Actors: nil, CoordinatorMayFire: false},
					},
				},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{WorkflowID: "plan", CurrentPhase: "approve"},
			Runtime: inject.WorkflowRuntimeSnapshot{
				BlueprintApproval: &inject.BlueprintApprovalView{Status: "pending"},
				Phases:            []inject.WorkflowPhaseRow{{ID: "approve", CompleteWhen: "human approves"}},
				PhaseExit:         &inject.PhaseExitView{Kind: "human_approval", HumanApproval: true},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{WorkflowID: "compose", CurrentPhase: "invoke"},
			Runtime: inject.WorkflowRuntimeSnapshot{
				Phases:    []inject.WorkflowPhaseRow{{ID: "invoke", CompleteWhen: "child completes"}},
				PhaseExit: &inject.PhaseExitView{Kind: "invoke", InvokeWorkflowID: "implement", CoordinatorAdvances: false, OpenGates: []string{"child_run_complete"}, DormantGates: []string{"only_one"}},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
			Runtime: inject.WorkflowRuntimeSnapshot{
				Phases: []inject.WorkflowPhaseRow{
					{ID: "work", Next: "work", CompleteWhen: "gates_satisfied", Gates: []inject.WorkflowGateState{{ID: "worker_cycle_ready", Dormant: true}}},
					{ID: "done", Terminal: true},
				},
				PhaseExit: &inject.PhaseExitView{Kind: "proof", AdvancesOnGates: true, Repeats: true, DormantGates: []string{"worker_cycle_ready"}},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
			Runtime: inject.WorkflowRuntimeSnapshot{
				Phases: []inject.WorkflowPhaseRow{
					{ID: "work", Next: "done", CompleteWhen: "gates_satisfied", Gates: []inject.WorkflowGateState{{ID: "worker_cycle_ready", Dormant: true}}},
					{ID: "done", Terminal: true},
				},
				PhaseExit: &inject.PhaseExitView{Kind: "proof", AdvancesOnGates: true, Repeats: false, DormantGates: []string{"worker_cycle_ready"}},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{WorkflowID: "bugbash", CurrentPhase: "hunt"},
			Runtime: inject.WorkflowRuntimeSnapshot{
				Topology: "bugbash",
				Phases: []inject.WorkflowPhaseRow{
					{ID: "hunt", Next: "done", CompleteWhen: "parallel_stages_complete", HostStartsWorkers: true},
					{ID: "done", Terminal: true},
				},
				PhaseExit: &inject.PhaseExitView{Kind: "open", CompleteWhen: "parallel_stages_complete", AdvancesOnGates: true},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{WorkflowID: "simple", CurrentPhase: "work"},
			Runtime: inject.WorkflowRuntimeSnapshot{
				Phases:    []inject.WorkflowPhaseRow{{ID: "work", CompleteWhen: "draft ready"}},
				PhaseExit: &inject.PhaseExitView{Kind: "open", CompleteWhen: "draft ready", CoordinatorAdvances: false},
			},
		},
		{
			RunContext: api.CoordinatorRunContext{},
			Runtime: inject.WorkflowRuntimeSnapshot{
				Phases:    []inject.WorkflowPhaseRow{{ID: "done", Terminal: true}},
				PhaseExit: &inject.PhaseExitView{Kind: "terminal"},
			},
		},
	}
}

func renderStructuralInjectVariants(
	ctx context.Context,
	s *Stock,
	injRenderer *prompts.InjectRenderer,
	cr coordRep,
	sum *CartesianSummary,
) error {
	zeroAuth := zeroToolAuthority(cr.auth)
	cases := []struct {
		ref  string
		data map[string]any
	}{
		{"agents-md", map[string]any{"mode": "index", "index": []map[string]any{{"path": "AGENTS.md", "bytes": 120}}}},
		{"agents-md", map[string]any{"mode": "context_limit", "limit": 8192}},
		{"agents-md", map[string]any{"mode": "unavailable"}},
		{"agents-md", map[string]any{"mode": "chain", "chain": []map[string]any{{"path": "AGENTS.md", "content": "Follow rules."}, {"path": "sub/AGENTS.md", "content": ""}}}},
		{"agents-md", map[string]any{"mode": "none"}},
		{"blueprint", map[string]any{"blueprint_path": "plan.md", "frontmatter": []map[string]any{{"key": "goal", "value": "ship"}}, "body": "## Goal\nShip."}},
		{"blueprint", map[string]any{"body": "Plain blueprint."}},
		{"scan-guidance-ephemeral", map[string]any{"summaries": []map[string]any{{"rule": "R1", "fix": "Validate input.", "count": 2}, {"rule": "R2", "count": 1}}}},
		{"synthesis-evidence", map[string]any{"execution_observations": "1 test run passed."}},
		{"synthesis-evidence", map[string]any{}},
		{"worker-round", map[string]any{"has_brief": true, "instruction_count": 2, "instructions_omitted": 0, "workspace": "refreshed", "prior_change": "shelved", "earlier_results": []string{"r1", "r2"}}},
		{"worker-round", map[string]any{"has_brief": true, "instruction_count": 2, "instructions_omitted": 2, "workspace": "retained", "prior_change": "open"}},
		{"worker-round", map[string]any{"has_brief": true, "instruction_count": 0, "instructions_omitted": 0, "workspace": "reset", "prior_change": "open"}},
		{"worker-round", map[string]any{"has_brief": false, "workspace": "retained", "prior_change": "none"}},
		{"worker-round", map[string]any{"has_brief": false, "workspace": "restarted", "prior_change": "none"}},
		{"worker-round", map[string]any{"round": 1, "started_by": "dispatch", "has_brief": true, "instruction_count": 0, "workspace": "", "prior_change": "", "start_rejected": true, "results_ahead": workerrecords.DefaultResultsAhead, "unhandled_results": 0}},
	}
	for i, tc := range cases {
		out, err := injRenderer.Render(ctx, tc.ref, tc.data)
		if err != nil {
			return err
		}
		sum.InjectAndGuidanceCount++
		if strings.TrimSpace(out) != "" {
			viols := checkClaimsOnce(s, fmt.Sprintf("structural-inject/%s[%d]", tc.ref, i), out, zeroAuth, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	readerCases := []struct {
		ref  string
		data map[string]any
	}{
		{"worker-messages", map[string]any{"recipient": "coordinator", "message_count": 2, "has_needs_reply": true, "more": 1, "messages": []map[string]any{{"from": "w1", "body": "Ready."}}}},
		{"worker-messages", map[string]any{"recipient": "worker", "message_count": 1, "has_needs_reply": false, "more": 0}},
	}
	for i, tc := range readerCases {
		out, err := injRenderer.RenderWithReader(ctx, cr.auth.Reader, tc.ref, tc.data)
		if err != nil {
			return err
		}
		sum.InjectAndGuidanceCount++
		if strings.TrimSpace(out) != "" {
			viols := checkClaimsOnce(s, fmt.Sprintf("reader-inject/%s[%d]", tc.ref, i), out, cr.auth, cr.state.SessionMode, cr.state.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	for i, tc := range executionStateVariants() {
		msg := inject.RenderExecutionStateMessage(ctx, injRenderer, "sess-exec", tc.window, inject.ExecutionStateScope{Check: tc.declared})
		sum.InjectAndGuidanceCount += len(msg.ContentParts)
		for pIdx, part := range msg.ContentParts {
			if strings.TrimSpace(part.Content) != "" {
				viols := checkClaimsOnce(s, fmt.Sprintf("structural-inject/execution-state[%d][%d]", i, pIdx), part.Content, zeroAuth, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
				sum.Violations = append(sum.Violations, viols...)
			}
		}
	}
	for i, view := range viewContextVariants() {
		out := inject.RenderViewContextBlock(ctx, injRenderer, "sess-view", view)
		sum.InjectAndGuidanceCount++
		if out != "" {
			viols := checkClaimsOnce(s, fmt.Sprintf("structural-inject/view-context[%d]", i), out, zeroAuth, "", "", toolvocabtest.SubjectSelfNow(), nil, nil, nil, false)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	return nil
}

// viewContextVariants are views a prompt can carry: every editor and worker
// file selection shape with a project folder, a search hit and findings; a
// hitless search with a worker folder; and nothing in view.
func viewContextVariants() []api.ViewContext {
	at := func(path string, line int) *api.ViewLocation {
		return &api.ViewLocation{Path: path, DisplayPath: path, Line: line}
	}
	return []api.ViewContext{
		{
			Editors: []api.ViewEditor{
				{DisplayPath: "a.go", Unsaved: true, Selection: &api.ViewSelection{StartLine: 1, EndLine: 5}},
				{DisplayPath: "b.go", Selection: &api.ViewSelection{StartLine: 3, EndLine: 3, Cursor: true}},
				{DisplayPath: "c.go", Selection: &api.ViewSelection{StartLine: 8, EndLine: 8}},
				{DisplayPath: "d.go"},
			},
			WorkerFiles: []api.ViewWorkerFile{
				{WorkerName: "worker-1", DisplayPath: "a.go", Selection: &api.ViewSelection{StartLine: 1, EndLine: 5}},
				{WorkerName: "worker-1", DisplayPath: "b.go", Selection: &api.ViewSelection{StartLine: 3, EndLine: 3, Cursor: true}},
				{WorkerName: "worker-1", DisplayPath: "c.go", Selection: &api.ViewSelection{StartLine: 8, EndLine: 8}},
				{WorkerName: "worker-1", DisplayPath: "d.go"},
			},
			Diffs:    []api.ViewPath{{DisplayPath: "a.go"}},
			Folder:   &api.ViewPath{DisplayPath: "src/"},
			Search:   &api.ViewSearch{Query: "main", Hit: at("src/main.go", 10)},
			Findings: []api.ViewFinding{{RuleID: "R1", Level: api.FindingLevel("high"), Location: at("a.go", 4)}, {RuleID: "R2", Level: api.FindingLevel("low")}},
		},
		{
			Folder: &api.ViewPath{DisplayPath: "src/", WorkerName: "worker-1"},
			Search: &api.ViewSearch{Query: "main"},
		},
		{},
	}
}

type executionStateCase struct {
	window   []api.Message
	declared string
}

// executionStateVariants are histories whose rows the product projects itself:
// rejected operations that ran and that did not, with and without the call that
// clears them, and executions that ran, did not run, and whose run is unknown.
func executionStateVariants() []executionStateCase {
	msg := func(tool, callID, batch string, args map[string]any, receipt *api.InvocationReceipt, fb ...api.ToolFeedback) api.Message {
		receipt.ID, receipt.Tool, receipt.ToolCallID = "inv-"+callID, tool, callID
		receipt.ArgsDigest = "digest-" + callID
		return api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Tool: tool, ToolCallID: callID, AssistantMessageID: batch,
			ToolArgs: args, Invocation: receipt, Feedback: fb,
		}}
	}
	rejected := func(ran bool, code string) *api.InvocationReceipt {
		return &api.InvocationReceipt{Status: api.InvocationStatusRejected, Invoked: new(ran), Failure: &api.InvocationFailure{Code: code}}
	}
	interrupted := func(ran *bool) *api.InvocationReceipt {
		return &api.InvocationReceipt{Status: api.InvocationStatusInterrupted, Invoked: ran,
			Failure: &api.InvocationFailure{Code: "TOOL_OWNER_INTERRUPTED", Retryable: ran != nil && !*ran}}
	}
	completed := func() *api.InvocationReceipt {
		return &api.InvocationReceipt{Status: api.InvocationStatusCompleted, Invoked: new(true)}
	}
	user := api.Message{ID: "u-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Fix the build."}
	// Four rows of each kind, so the oldest is omitted.
	full := []api.Message{
		user,
		msg("write", "c-0", "b-1", map[string]any{"path": "old.go"}, rejected(false, "PATH_DENIED")),
		msg("write", "c-1", "b-1", map[string]any{"path": "a.go"}, rejected(true, "MUTATION_BROKE_PARSE")),
		msg("write", "c-2", "b-1", map[string]any{"path": "b.go"}, rejected(false, "PROGRESS_MISSING")),
		msg("write", "c-3", "b-1", nil, rejected(false, "PATH_DENIED")),
		msg("skills_read", "c-skill", "b-2", nil, completed()),
		msg("request_tools", "c-request", "b-2", nil, completed()),
		msg("command", "c-4", "b-2", map[string]any{"command": "echo 0"}, completed()),
		msg("command", "c-5", "b-2", map[string]any{"command": "./task test:short", "cwd": "@primary"}, &api.InvocationReceipt{
			Status: api.InvocationStatusError, Invoked: new(true), Failure: &api.InvocationFailure{Code: "COMMAND_NOT_FOUND"},
			SourceVerdict: api.SourceVerdictFailed, SourceRevision: "abc", SourceRootDigest: "def",
		}, api.ToolFeedback{Code: "COMMAND_NOT_FOUND", Details: map[string]any{"resolvable": "task"}}),
		msg("command", "c-6", "b-2", map[string]any{"command": "make deploy"}, interrupted(nil)),
		msg("command", "c-7", "b-2", map[string]any{"command": "make test"}, interrupted(new(false))),
	}
	stopped := msg("command", "c-10", "b-1", map[string]any{"command": "mkdir -p build"}, completed())
	stopped.ToolResult.CommandProgram = &api.CommandProgramReceipt{
		ID: "prog-1", ParentReceiptID: stopped.ToolResult.Invocation.ID,
		State: api.CommandProgramStateRejected, StopCode: "PROGRESS_MISSING",
	}
	failedJob := completed()
	failedJob.SourceVerdict = api.SourceVerdictFailed
	ended := func(callID, command, verdict string, status int) api.Message {
		receipt := completed()
		receipt.SourceVerdict = verdict
		message := msg("command", callID, "b-1", map[string]any{"command": command}, receipt)
		message.ToolResult.CommandProgram = &api.CommandProgramReceipt{
			ID: "prog-" + callID, ParentReceiptID: receipt.ID, State: api.CommandProgramStateCompleted, StatusCode: &status,
		}
		return message
	}
	// A command stopped before it ran, a change whose tool was not offered yet,
	// and the failed end of a job that a later command waited for.
	stoppedCommand := []api.Message{
		user,
		msg("write", "c-9", "b-1", map[string]any{"path": "c.go"}, rejected(false, "TOOL_NOT_OFFERED")),
		stopped,
		msg("request_tools", "c-request-2", "b-2", nil, completed()),
		msg("command", "c-11", "b-2", map[string]any{"command": "wait cmd-1"}, failedJob),
	}
	return []executionStateCase{
		{window: full, declared: "./task test:digest"},
		{window: stoppedCommand},
		// Commands that ended, with and without a check among them.
		{window: []api.Message{user, ended("c-12", "ls missing", api.SourceVerdictFailed, 2), ended("c-13", "make", api.SourceVerdictPassed, 0)}},
		{window: []api.Message{user, ended("c-14", "ls missing", api.SourceVerdictFailed, 2), ended("c-15", "make test | verify", api.SourceVerdictFailed, 1)}},
		{window: []api.Message{user, msg("command", "c-8", "b-1", map[string]any{"command": "make"}, interrupted(new(true)))}},
	}
}

func runWorkerInjectRenders(
	ctx context.Context,
	s *Stock,
	wReps []workerRep,
	sum *CartesianSummary,
) error {
	injRenderer := prompts.NewInjectRenderer(s.Engine())
	now := time.Date(2026, 8, 1, 14, 0, 0, 0, time.UTC)
	jobs := []bgprocess.JobSnapshot{
		{Handle: "wcmd-1", Mode: bgprocess.JobModeAwaited, OriginTool: "command", StartedAt: now.Add(-10 * time.Second), Timeout: time.Minute, Stages: []hostcmd.StageResult{{Command: "ls"}}},
		{Handle: "wcmd-2", Mode: bgprocess.JobModeBackground, OriginTool: "command", StartedAt: now.Add(-time.Minute), Exited: true, ExitCode: 0},
	}

	firstOfReader := map[int]bool{}
	for _, i := range distinctReaderIndexes(len(wReps), func(i int) prompts.Reader { return wReps[i].auth.Reader }) {
		firstOfReader[i] = true
	}
	for idx, wr := range wReps {
		wCmd := inject.RenderCommandJobsBlock(ctx, injRenderer, wr.auth.Reader, "wsess", jobs, now, "worker")
		if wCmd != "" {
			sum.WorkerArtifactCount++
			viols := checkClaimsOnce(s, "worker/command-jobs ("+wr.ws.ID+")", wCmd, wr.auth, wr.ws.ParentSessionMode, wr.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
			sum.Violations = append(sum.Violations, viols...)
		}

		// RenderWorkerBoardInject
		for _, snap := range []api.BoardSnapshot{
			{Repo: api.RepoBrief{Languages: []string{"Go"}, FileCount: 12, Layout: api.RepoLayout{Files: []string{"main.go"}}}},
			scanLimitedBoard(),
		} {
			bText, err := inject.RenderWorkerBoardInject(ctx, injRenderer, folderReader(wr.auth.Reader), "wsess", snap, packboard.InjectScopeFull, true, false, now)
			if err != nil {
				return err
			}
			if bText != "" {
				sum.WorkerArtifactCount++
				viols := checkClaimsOnce(s, "worker/board-orientation ("+wr.ws.ID+")", bText, wr.auth, wr.ws.ParentSessionMode, wr.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
				sum.Violations = append(sum.Violations, viols...)
			}
		}

		// RenderWorkerLegInject, RenderWorkerTaskAssignment, taskbrief.RenderPreamble
		legVariants := workerLegContexts()
		for lIdx, lc := range legVariants {
			if lIdx > 0 && !firstOfReader[idx] {
				continue
			}
			for folders, reader := range []prompts.Reader{wr.auth.Reader, folderReader(wr.auth.Reader)} {
				legText, lErr := inject.RenderWorkerLegInject(ctx, injRenderer, reader, "wsess", lc)
				if lErr != nil {
					return lErr
				}
				if legText != "" {
					sum.WorkerArtifactCount++
					viols := checkClaimsOnce(s, fmt.Sprintf("worker/leg[%d] folders=%d (%s)", lIdx, folders, wr.ws.ID), legText, wr.auth, wr.ws.ParentSessionMode, wr.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
					sum.Violations = append(sum.Violations, viols...)
				}
			}
		}

		if firstOfReader[idx] {
			runReservationNoticeRenders(s, wr, sum)
		}
		if err := renderWorkerAssignmentAndPreamble(ctx, s, injRenderer, wr, firstOfReader[idx], sum); err != nil {
			return err
		}
	}
	return nil
}

func workerLegContexts() []inject.WorkerLegContext {
	manyLeaves := make([]string, 260)
	for i := range manyLeaves {
		manyLeaves[i] = fmt.Sprintf("leaf-%d", i)
	}
	return []inject.WorkerLegContext{
		{
			LegID: "leg-1", AgentType: "implementer", WorkflowID: "implement", PhaseID: "execute",
			TopologyPattern: "fanout", WorkspaceKind: api.WorkerWorkspaceKindOwnFolder, RequiresIsolation: true,
			FailedLeaves:       manyLeaves,
			CompletionCriteria: append([]string{"Tests pass"}, manyLeaves...),
			Checklist:          []string{"Inspect target", "Verify"},
			ScanDigest:         []string{"0 critical findings"},
			HasPeerFindings:    true,
			SiblingNotesMore:   true,
			SiblingNotesAfter:  8,
			SiblingNotes: []inject.SiblingNote{
				{ID: 1, HasBody: true, Agent: "scout", Summary: "Found entrypoint", Ref: "finding#1"},
				{ID: 0, HasBody: false, Summary: "Quick note"},
			},
			ReservedPaths: []inject.ReservedPath{
				{Path: "pkg/a.go", Worker: "peer-a", LegLabel: "slice-a"},
				{Path: "pkg/b.go"},
				{Path: "internal/auth/login.go", Worker: "peer-b"},
			},
			LayoutTopLevel: []string{"cmd/", "internal/"},
			ReviewHandle:   "rev-1",
			ReviewWorker:   "impl-a",
			ViewKind:       "materialized",
			OtherWorkers:   inject.OtherWorkersOpen,
		},
		{
			WorkspaceKind:     api.WorkerWorkspaceKindOwnFolder,
			RequiresIsolation: true,
			ViewKind:          "mounted",
		},
		{
			WorkspaceKind:     api.WorkerWorkspaceKindOwnFolder,
			RequiresIsolation: true,
			ViewKind:          "mounted",
			OtherWorkers:      inject.OtherWorkersOpen,
		},
		{
			WorkspaceKind: api.WorkerWorkspaceKindProject,
			ViewKind:      "mounted",
			OtherWorkers:  inject.OtherWorkersOpen,
			ReservedPaths: []inject.ReservedPath{{Path: "pkg/a.go", Worker: "peer-a"}},
		},
		{
			WorkspaceKind:     api.WorkerWorkspaceKindOwnFolder,
			RequiresIsolation: true,
			ViewKind:          "mounted",
			OtherWorkers:      inject.OtherWorkersUnread,
		},
		{
			WorkspaceKind:       api.WorkerWorkspaceKindReviewedState,
			RequiresIsolation:   false,
			ReservedPathsUnread: true,
			ReviewHandle:        "rev-2",
			ViewKind:            "mounted",
		},
		{
			WorkspaceKind:     api.WorkerWorkspaceKindProject,
			RequiresIsolation: false,
			ViewKind:          "mounted",
		},
		{
			WorkspaceKind:     api.WorkerWorkspaceKindUnreadable,
			RequiresIsolation: false,
			ViewKind:          "mounted",
		},
	}
}

func renderWorkerAssignmentAndPreamble(
	ctx context.Context,
	s *Stock,
	injRenderer *prompts.InjectRenderer,
	wr workerRep,
	firstOfReader bool,
	sum *CartesianSummary,
) error {
	mode := api.TaskScopeModeRead
	if wr.auth.Reader.Held()["command_mutation"] {
		mode = api.TaskScopeModeWrite
	}
	assignVariants := []map[string]any{
		{
			"scan_inventory": "2 scanners active", "coverage_assignment": `{"obligations":1}`, "coverage_required": true,
			"worker_name": "w-alpha", "round_instructions": "Focus on edge cases", "view_kind": "materialized",
			"agent_type": wr.ws.AgentID, "worker_job_id": "job-1",
			"charter": spawn.CharterRows(api.WorkerTaskCharter{
				Goal: "Complete assigned slice", SharedContext: "Repo uses Go 1.24",
				KnownFacts: []string{"Fact 1"}, Constraints: []string{"Stay in scope"},
				DoneWhen: []string{"Verified"}, ContextRefs: []string{"AGENTS.md"},
			}),
			"scope_mode": string(mode), "scope_paths": []string{"internal/a/**"}, "linked_checkout": true,
			"file_orientations": []map[string]any{
				{"path": "internal/a/a.go", "total_lines": 80, "size_bytes": 2048, "source": "ast", "symbols": []map[string]any{{"kind": "func", "name": "Run", "line": 10}, {"kind": "type", "name": "Cfg", "line": 4}}, "symbols_elided": 2},
				{"path": "internal/a/empty.go", "total_lines": 5, "size_bytes": 60, "source": "head"},
			},
			"attachments": []map[string]any{
				{"filename": "spec.txt", "mime": "text/plain", "path": "@attachment/spec.txt", "kind": "text", "hint": "text", "size_bytes": 128},
				{"filename": "note.txt", "mime": "text/plain", "path": "@attachment/note.txt", "kind": "text", "hint": "text"},
			},
			"handed_over":       []string{"notes.md", "reference"},
			"recorded_verdicts": []map[string]any{{"phase": "claims", "evidence_key": "survey_claims", "fields": []map[string]any{{"name": "status", "value": "pass"}}}},
			"elisions": []map[string]any{
				{"list": inject.CutListOutlineSymbols, "subject": "internal/a/a.go", "shown": 2, "omitted": 1, "total": 3},
			},
		},
		{
			"charter": spawn.CharterRows(api.WorkerTaskCharter{Goal: "Read scope", DoneWhen: []string{"Summarized"}}), "scope_mode": "read",
		},
		{
			"charter": spawn.CharterRows(api.WorkerTaskCharter{Goal: "Minimal", DoneWhen: []string{"Done"}}),
		},
	}
	for aIdx, av := range assignVariants {
		if aIdx > 0 && !firstOfReader {
			continue
		}
		aText, err := anchor.RenderInformWithReader(ctx, anchor.InjectWorkerTaskAssignment, anchor.MatchContext{Surface: "worker", SessionID: "wsess"}, injRenderer, wr.auth.Reader, av)
		if err != nil {
			return err
		}
		if strings.TrimSpace(aText) != "" {
			sum.WorkerArtifactCount++
			viols := checkClaimsOnce(s, fmt.Sprintf("worker/task-assignment[%d] (%s)", aIdx, wr.ws.ID), aText, wr.auth, wr.ws.ParentSessionMode, wr.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
			sum.Violations = append(sum.Violations, viols...)
		}
	}

	// taskbrief.RenderPreamble (plus direct linked_checkout / scope_absent variants)
	pBlock, err := taskbrief.RenderPreamble(ctx, injRenderer, wr.auth.Reader, "wsess", "", []string{"internal/**"}, &api.TaskScope{Mode: mode, Paths: []string{"internal/a/**"}})
	if err != nil {
		return err
	}
	if strings.TrimSpace(pBlock) != "" {
		sum.WorkerArtifactCount++
		viols := checkClaimsOnce(s, "worker/task-preamble ("+wr.ws.ID+")", pBlock, wr.auth, wr.ws.ParentSessionMode, wr.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
		sum.Violations = append(sum.Violations, viols...)
	}
	if firstOfReader {
		for _, pv := range []map[string]any{
			{"touch_paths": []string{"internal/new/**"}, "scope_mode": "write", "scope_paths": []string{"internal/new/**"}, "scope_absent": true, "linked_checkout": true},
			{"scope_mode": "write", "scope_paths": []string{"$scratch/list.md"}, "only_scratch": true},
			{"scope_mode": "read"},
		} {
			rawP, pErr := injRenderer.RenderWithReader(ctx, wr.auth.Reader, "worker-task-preamble", pv)
			if pErr != nil {
				return pErr
			}
			sum.WorkerArtifactCount++
			viols := checkClaimsOnce(s, "worker/task-preamble-var ("+wr.ws.ID+")", rawP, wr.auth, wr.ws.ParentSessionMode, wr.ws.Posture, toolvocabtest.SubjectSelfNow(), nil, nil, nil, true)
			sum.Violations = append(sum.Violations, viols...)
		}
	}
	return nil
}
