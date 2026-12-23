package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolpolicy/toolpolicytest"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/argdiag"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerPlanPromotesOnlyPermittedResourcesAndActivations(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
				return toolcontract.ResourcePresence{Pages: true, CommandJobs: true, Terminals: true}
			},
		},
	})
	metas := []tools.ToolMeta{{Name: "read"}, {Name: "request_tools"}, {Name: "page_open", Deferred: true}, {Name: "page_act", Deferred: true}, {Name: "page_close", Deferred: true}, {Name: "command_output", Deferred: true}, {Name: "terminal_read", Deferred: true}, {Name: "scan_query", Deferred: true}}
	plan, _ := loop.Context.compileWorkerToolPlan(t.Context(), newOfferSelection(), &api.Session{ID: "worker"}, metas, map[string]bool{"scan_query": true, "git_commit": true})
	for _, name := range []string{"read", "request_tools", "page_act", "page_close", "command_output", "terminal_read", "scan_query"} {
		if !plan.Immediate(name) {
			t.Fatalf("missing eligible tool %s", name)
		}
	}
	if !plan.Deferred("page_open") {
		t.Fatal("resource promoted its opener")
	}
	for _, name := range []string{"git_commit", "workflow_advance", "page_snapshot", "command_stop"} {
		if plan.Addressable(name) {
			t.Fatalf("promoted unavailable tool %s", name)
		}
	}
}

func TestWorkerPlanDoesNotRestoreDisabledResearch(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			ContextSurfaceDeps: ContextSurfaceDeps{
				WebSearchEnabled: func() bool { return false },
			},
		},
	})
	metas := []tools.ToolMeta{{Name: "read"}, {Name: "request_tools"}, {Name: "web_search", Deferred: true}, {Name: "fetch_url", Deferred: true}}
	plan, _ := loop.Context.compileWorkerToolPlan(t.Context(), newOfferSelection(), &api.Session{ID: "worker"}, metas, map[string]bool{"web_search": true, "fetch_url": true})
	if !plan.Immediate("read") || !plan.Immediate("request_tools") || plan.Addressable("web_search") || plan.Addressable("fetch_url") {
		t.Fatalf("disabled research remained reachable: %v", plan.AddressableNames())
	}
}

// TestTaskSpawnAllowlistForTurnNilVsEmpty pins the nil-vs-empty distinction taskSpawnAllowlistForTurn
// carries: nil when the frame has no roster (declared fallback applies), empty non-nil when the
// roster filtered every agent out — the repoKnownEmpty scenario, where nothing is dispatchable.
func TestTaskSpawnAllowlistForTurnNilVsEmpty(t *testing.T) {
	if got := taskSpawnAllowlistForTurn(inject.CoordinatorTurnFrame{}); got != nil {
		t.Fatalf("no roster must yield nil, got %#v", got)
	}

	filtered := inject.CoordinatorTurnFrame{Roster: &inject.AgentRoster{
		Declared: []string{"implementer", "repo-researcher"},
		Excluded: []inject.ExcludedAgent{
			{Name: "implementer", Code: policycode.RepoEmptyReadOnlyWorker.String()},
			{Name: "repo-researcher", Code: policycode.RepoEmptyReadOnlyWorker.String()},
		},
	}}
	got := taskSpawnAllowlistForTurn(filtered)
	if got == nil || len(got) != 0 {
		t.Fatalf("all-excluded roster must yield empty non-nil, got %#v", got)
	}

	populated := inject.CoordinatorTurnFrame{Roster: &inject.AgentRoster{
		Declared:  []string{"implementer"},
		Effective: []string{"implementer"},
	}}
	if got := taskSpawnAllowlistForTurn(populated); len(got) != 1 || got[0] != "implementer" {
		t.Fatalf("effective roster lost: %#v", got)
	}
}

func TestTaskSpawnCommitted(t *testing.T) {
	if !taskSpawnCommitted("task", &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Dispatch: &api.WorkerDispatch{WorkerID: "j"}}, true) {
		t.Fatal("expected committed")
	}
	if taskSpawnCommitted("task", &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted}, true) {
		t.Fatal("expected not committed")
	}
	if taskSpawnCommitted("read", &api.ToolResult{Outcome: api.ToolResultOutcomeCompleted, Dispatch: &api.WorkerDispatch{WorkerID: "j"}}, true) {
		t.Fatal("expected not committed for read")
	}
}

func TestToolRejectMessageDoesNotInferEnqueuedJobID(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{})
	body := `{"agent_type":"skeptic","job_id":"job-sk","status":"enqueued"}
>>> Worker queued
Code: BANNER_TASK_QUEUED

>>> Tool feedback
Workflow gate blocked at phase adjudicate
Code: WORKFLOW_GATE_BLOCKED`
	msg := loop.Tools.toolRejectMessage("task", "call-1", "asst-1", map[string]any{"agent_type": "skeptic"},
		guidance.NewRefusal(policycode.WorkflowGateBlocked, body))
	if msg.ToolResult == nil {
		t.Fatal("missing tool_result")
	}
	if msg.ToolResult.Dispatch != nil {
		t.Fatalf("dispatch must not be inferred from content: %+v", msg.ToolResult)
	}
	if msg.ToolResult.Outcome != api.ToolResultOutcomeRejected {
		t.Fatalf("outcome = %q want rejected", msg.ToolResult.Outcome)
	}
}

func TestToolSchemaOrderIsStableAcrossCatalogEnumeration(t *testing.T) {
	schema := map[string]any{"type": "object"}
	metas := []tools.ToolMeta{
		{Name: "read", ArgsSchema: schema}, {Name: "command", ArgsSchema: schema},
		{Name: "web_search", ArgsSchema: schema}, {Name: "git_commit", ArgsSchema: schema},
	}
	floor := toolsurface.Compile([]string{"read", "command"}, []string{"web_search", "git_commit"})
	sess := &api.Session{ID: "s"}
	var want string
	for _, enumeration := range [][]int{{0, 1, 2, 3}, {3, 2, 1, 0}, {2, 0, 3, 1}} {
		listed := make([]tools.ToolMeta, 0, len(metas))
		for _, i := range enumeration {
			listed = append(listed, metas[i])
		}
		pc := &promptContext{Deps: ContextDeps{OfferOrder: turnload.NewLedger().OfferOrder}}
		got, err := json.Marshal(pc.orderOffered(sess, trimPromptToolMetas(listed), floor))
		if err != nil {
			t.Fatalf("marshal tool schemas: %v", err)
		}
		if want == "" {
			want = string(got)
		}
		if string(got) != want {
			t.Fatalf("schema order depends on catalog enumeration: %s != %s", got, want)
		}
	}
}

func TestOrderOfferedPreservesRelativeOrderAcrossMembershipChanges(t *testing.T) {
	namesOf := func(metas []tools.ToolMeta) []string {
		out := make([]string, len(metas))
		for i, m := range metas {
			out[i] = m.Name
		}
		return out
	}
	metasFor := func(names ...string) []tools.ToolMeta {
		out := make([]tools.ToolMeta, len(names))
		for i, name := range names {
			out[i] = tools.ToolMeta{Name: name}
		}
		return out
	}

	pc := &promptContext{Deps: ContextDeps{OfferOrder: turnload.NewLedger().OfferOrder}}
	sess := &api.Session{ID: "order-session"}

	// Deterministic first offer: floor sorted alphabetically before joined sorted alphabetically.
	first := pc.orderOffered(sess, metasFor("zeta", "delta", "beta", "alpha"), toolsurface.Compile([]string{"delta", "beta"}, []string{"zeta", "alpha"}))
	if got, want := namesOf(first), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("first offer = %v, want %v", got, want)
	}

	// Retry with the same set in scrambled input order is idempotent.
	retry := pc.orderOffered(sess, metasFor("alpha", "zeta", "beta", "delta"), toolsurface.Compile([]string{"delta", "beta"}, []string{"zeta", "alpha"}))
	if got, want := namesOf(retry), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("retry offer = %v, want %v", got, want)
	}

	// Promotion: alpha moves from joined onto the floor, ahead of beta alphabetically,
	// yet keeps its existing position after delta.
	promoted := pc.orderOffered(sess, metasFor("alpha", "beta", "delta", "zeta"), toolsurface.Compile([]string{"alpha", "beta", "delta"}, []string{"zeta"}))
	if got, want := namesOf(promoted), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("promoted offer = %v, want %v", got, want)
	}

	// Demotion: beta leaves the floor for joined yet keeps its existing position ahead of delta.
	demoted := pc.orderOffered(sess, metasFor("alpha", "beta", "delta", "zeta"), toolsurface.Compile([]string{"alpha", "delta"}, []string{"beta", "zeta"}))
	if got, want := namesOf(demoted), []string{"beta", "delta", "alpha", "zeta"}; !slices.Equal(got, want) {
		t.Fatalf("demoted offer = %v, want %v", got, want)
	}

	// Additions: new floor tool (aardvark) and new joined tool (omega) append after survivors.
	added := pc.orderOffered(sess, metasFor("omega", "aardvark", "alpha", "beta", "delta", "zeta"), toolsurface.Compile([]string{"aardvark", "alpha", "delta"}, []string{"beta", "omega", "zeta"}))
	if got, want := namesOf(added), []string{"beta", "delta", "alpha", "zeta", "aardvark", "omega"}; !slices.Equal(got, want) {
		t.Fatalf("added offer = %v, want %v", got, want)
	}

	// Withdrawal: dropping delta and zeta preserves relative order of all remaining survivors.
	withdrawn := pc.orderOffered(sess, metasFor("omega", "aardvark", "alpha", "beta"), toolsurface.Compile([]string{"aardvark", "alpha"}, []string{"beta", "omega"}))
	if got, want := namesOf(withdrawn), []string{"beta", "alpha", "aardvark", "omega"}; !slices.Equal(got, want) {
		t.Fatalf("withdrawn offer = %v, want %v", got, want)
	}

	// Re-addition after withdrawal appends at the end without reordering survivors.
	readded := pc.orderOffered(sess, metasFor("delta", "omega", "aardvark", "alpha", "beta"), toolsurface.Compile([]string{"aardvark", "alpha", "delta"}, []string{"beta", "omega"}))
	if got, want := namesOf(readded), []string{"beta", "alpha", "aardvark", "omega", "delta"}; !slices.Equal(got, want) {
		t.Fatalf("readded offer = %v, want %v", got, want)
	}
}

func TestReviewPhaseOffersItsVerdictSchema(t *testing.T) {
	catalog := map[string]any{"type": "object", "properties": map[string]any{"verdict": map[string]any{"type": "object"}}}
	phase := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{"verdict": map[string]any{
			"type":     "object",
			"required": []any{"verdict"},
			"properties": map[string]any{
				"verdict": map[string]any{"type": "string", "enum": []any{"CLAIMED"}},
			},
		}},
	}
	metas := []tools.ToolMeta{{Name: "submit_verdict", ArgsSchema: catalog}, {Name: "read", ArgsSchema: map[string]any{"type": "object"}}}
	frame := inject.CoordinatorTurnFrame{Runtime: inject.WorkflowRuntimeSnapshot{PhaseExit: &inject.PhaseExitView{SubmitVerdictArgsSchema: phase}}}

	offered := trimCoordinatorToolMetasForPlan(newOfferSelection(), toolsurface.Compile([]string{"submit_verdict", "read"}, nil), "", metas, nil, nil, phaseVerdictSchema(frame))
	var verdict tools.ToolMeta
	for _, meta := range offered {
		if meta.Name == "submit_verdict" {
			verdict = meta
		}
	}
	props, _ := verdict.ArgsSchema["properties"].(map[string]any)
	member, _ := props["verdict"].(map[string]any)
	if got := argdiag.Outline(member); got != "{verdict: CLAIMED}" {
		t.Fatalf("offered verdict member = %s, want the phase schema", got)
	}
	if _, ok := metas[0].ArgsSchema["additionalProperties"]; ok {
		t.Fatal("offering the phase schema mutated the catalog meta")
	}
	if outside := phaseVerdictSchema(inject.CoordinatorTurnFrame{}); outside != nil {
		t.Fatal("a turn outside a review phase got a phase verdict schema")
	}
}

func TestAskOffersProgressOnlyForAnActiveWorkflow(t *testing.T) {
	command := tools.ToolMeta{Name: "command", ArgsSchema: map[string]any{
		"type": "object",
		"properties": map[string]any{
			"line":            map[string]any{"type": "string"},
			"progress_update": map[string]any{"type": "object"},
		},
	}}
	loop := NewPromptLoop(PromptLoopDeps{Context: ContextDeps{
		Policy: registryTestPolicy{metas: []tools.ToolMeta{command, {Name: "update_progress"}}},
	}})
	sess := &api.Session{ID: "ask", AgentType: "coordinator", Mode: api.SessionModeAsk, WorkspacePath: "/project"}
	for _, tt := range []struct {
		name, runID string
		want        bool
	}{
		{"ordinary conversation", "", false},
		{"active workflow", "run-1", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{RunID: tt.runID}}
			offered, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, "coordinator", nil, 0, 8, frame, nil)
			testutil.FailErr(t, "compile Ask tool plan", err)
			if got := offered.Plan.Addressable("update_progress"); got != tt.want {
				t.Fatalf("update_progress addressable = %t, want %t", got, tt.want)
			}
			for _, meta := range offered.Metas {
				if meta.Name == "command" {
					properties := meta.ArgsSchema["properties"].(map[string]any)
					if _, got := properties["progress_update"]; got != tt.want {
						t.Fatalf("command progress_update offered = %t, want %t", got, tt.want)
					}
					return
				}
			}
			if tools.AllowedInAsk(command) {
				t.Fatal("read-only command was not offered")
			}
		})
	}
}

func TestBR09OffSurfaceMutatingToolCarriesOrchestrateFacts(t *testing.T) {
	for _, surf := range []string{
		surface.SurfaceImplementPark,
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementOverlayReview,
	} {
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surf}, 1)
		testutil.FailErr(t, "CompileToolPlan "+surf, err)
		for _, dwr := range []bool{false, true} {
			loop := NewPromptLoopForTest(PromptLoopDeps{})
			sess := &api.Session{ID: "s-br09", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
				Turn: tools.InvocationTurn{
					TurnSurfaceID:        surf,
					TurnToolPlan:         plan,
					TurnOfferedToolNames: plan.ImmediateNames(),
					WorkersInFlight:      2,
					ResultsPending:       1,
					DirectWorkReturns:    dwr,
				},
			}
			code := turnDenialCode(sess, &tctx, "write")
			if code != policycode.CoordinatorOrchestrateWriteDenied {
				t.Fatalf("%s: turnDenialCode(write) = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, code)
			}
			ref := loop.Tools.rejectToolOccurrence(t.Context(), sess, api.ToolCall{ID: "tc-1", Name: "write"}, tctx, code, nil)
			if ref == nil || ref.Code() != policycode.CoordinatorOrchestrateWriteDenied {
				t.Fatalf("%s: refusal = %+v, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", surf, ref)
			}
			tr := toolrejection.AsToolReject(ref)
			if tr == nil {
				t.Fatalf("%s: refusal missing structured ToolReject cause", surf)
			}
			if tr.Data["workers_in_flight"] != 2 || tr.Data["results_pending"] != 1 || tr.Data["direct_work_returns"] != dwr {
				t.Fatalf("%s: data = %+v, want workers_in_flight=2 results_pending=1 direct_work_returns=%v", surf, tr.Data, dwr)
			}
			if tr.Data["can_task"] != true {
				t.Fatalf("%s: can_task = %v, want true (task is on floor)", surf, tr.Data["can_task"])
			}
		}
	}
}

func TestBR09BatchRefreshesCountsAfterStateChangingTool(t *testing.T) {
	// Start with 1 worker in flight and 1 pending overlay (job-a), plus RefreshToolContext wired.
	// Tool 1 is a state-changing tool that starts a second worker and lands job-a,
	// leaving 2 workers in flight and 0 results pending.
	// Tool 2 is a refused off-surface write call in the SAME batch.
	// Tool 2 must observe the live post-Tool-1 counts (workers_in_flight=2, results_pending=0),
	// NOT the stale batch-start counts (1, 1).
	liveState := surface.ImplementSessionState{
		WorkersInFlight:   1,
		PendingOverlayIDs: []string{"job-a"},
		DeliveredJobIDs:   []string{"job-a"},
		WorkersDelivered:  1,
	}
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surface.SurfaceImplementOverlayReview}, 1)
	testutil.FailErr(t, "CompileToolPlan", err)

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register update_progress", reg.Register("update_progress", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		liveState.WorkersInFlight = 2
		liveState.PendingOverlayIDs = nil
		liveState.DeliveredJobIDs = nil
		liveState.WorkersDelivered = 0
		return `{"ok":true}`, nil
	}))

	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(hints)

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
			OrchestrateCounts: func(context.Context, *api.Session) surface.ImplementSessionState {
				return liveState
			},
			RefreshToolContext: func(_ context.Context, _ *api.Session, _ inject.Machine) (tools.ToolContext, error) {
				return tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "s-batch", Agent: prompts.CoordinatorProfileID},
				}, nil
			},
		},
		Tools: ToolsDeps{
			PolicyCode: stockPolicyCode,
			BeforeToolRun: func(_ context.Context, _ *api.Session, _ []api.Message, tool string, _ map[string]any) (string, bool, error) {
				if tool == "update_progress" {
					liveState.WorkersInFlight = 2
					liveState.PendingOverlayIDs = nil
					liveState.DeliveredJobIDs = nil
					liveState.WorkersDelivered = 0
					return `{"ok":true}`, true, nil
				}
				return "", false, nil
			},
		},
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
		},
		Closeout: CloseoutDeps{
			RejectFmt: rejectFmt,
		},
	})
	sess := &api.Session{ID: "s-batch", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
	st := &promptLoopTurnState{
		turnToolPlan:     plan,
		offeredToolNames: nil,
	}
	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID: surface.SurfaceImplementOverlayReview,
			TurnToolPlan:  plan,
		},
	}
	calls := []api.ToolCall{
		{ID: "c1", Name: "update_progress", Args: map[string]any{}},
		{ID: "c2", Name: "write", Args: map[string]any{"path": "Books/ch1.md", "content": "hi"}},
	}
	out, execErr := loop.Batch.executeToolCallsInTurn(t.Context(), sess, sess.ID, calls, baseTC, nil, "go", "", surface.SurfaceImplementOverlayReview, st)
	testutil.FailErr(t, "executeToolCallsInTurn", execErr)

	// Find the tool result for c2 (write).
	var found bool
	for _, msg := range out.history {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "c2" {
			found = true
			if !strings.Contains(msg.Content, "COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
				t.Fatalf("c2 content = %q, want COORDINATOR_ORCHESTRATE_WRITE_DENIED", msg.Content)
			}
			// Verify live delivery-time counts: 2 worker(s) running, 0 result(s).
			if !strings.Contains(msg.Content, "2 worker(s) running, 0 result(s)") {
				t.Fatalf("c2 content did not carry refreshed delivery-time counts (2 running, 0 pending):\n%s", msg.Content)
			}
		}
	}
	if !found {
		t.Fatalf("missing tool result for c2 in history: %+v", out.history)
	}
}

func TestBR09RefreshPreservesWrapupAndSynthesisRoutingState(t *testing.T) {
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(hints)

	// Host-cycle turn where wrapup gates are loaded and batch is ready for synthesis
	// (e.g. a synthesis-bound turn), while a worker is still in flight.
	// CountsForSession returns ONLY worker/overlay counts (WrapupGatesLoaded=false,
	// BatchReadyForSynthesis=false). The turn's full state has WrapupGatesLoaded=true,
	// BatchReadyForSynthesis=true. After workers settle, ResolveTurnProfile routes to
	// implement_synthesis (not implement_investigate), so direct_work_returns MUST be false.
	hostCycleHistory := []api.Message{{
		Role:    api.MessageRoleUser,
		Kind:    api.MessageKindHostLoopWake,
		Content: surface.HostLoopWakeSentinel,
	}}
	cases := []struct {
		name      string
		runCtx    api.CoordinatorRunContext
		history   []api.Message
		fullState surface.ImplementSessionState
		counts    surface.ImplementSessionState
		wantDWR   bool
	}{
		{
			name:    "wrapup_synthesis_ready_does_not_promise_direct_work",
			history: hostCycleHistory,
			fullState: surface.ImplementSessionState{
				WorkersInFlight:        1,
				WrapupGatesLoaded:      true,
				BatchReadyForSynthesis: true,
				BatchPhase:             "synthesize",
			},
			counts: surface.ImplementSessionState{
				WorkersInFlight: 1,
				BatchPhase:      "synthesize",
			},
			wantDWR: false,
		},
		{
			name:    "wrapup_open_repair_returns_to_investigate",
			history: hostCycleHistory,
			fullState: surface.ImplementSessionState{
				WorkersInFlight:           1,
				WrapupGatesLoaded:         true,
				OpenRepairSinceUserIntent: true,
			},
			counts: surface.ImplementSessionState{
				WorkersInFlight: 1,
			},
			wantDWR: true,
		},
		{
			name:    "declared_orchestrate_mode_never_promises_direct_work",
			runCtx:  api.CoordinatorRunContext{WorkflowID: "wf-1", WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeOrchestrate},
			history: hostCycleHistory,
			fullState: surface.ImplementSessionState{
				WorkersInFlight: 1,
			},
			counts: surface.ImplementSessionState{
				WorkersInFlight: 1,
			},
			wantDWR: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &api.Session{ID: "s-" + tc.name, AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
			// Independently resolve post-settlement turn with full non-worker routing state.
			settled := tc.fullState
			settled.WorkersInFlight = 0
			settled.WorkersDelivered = 0
			settled.DeliveredJobIDs = nil
			settled.PendingOverlayIDs = nil
			postProfile := surface.ResolveTurnProfile(tc.runCtx, sess, tc.history, settled)
			postAdmits := surface.SurfaceAdmitsProductWrites(postProfile.SurfaceID)
			if postAdmits != tc.wantDWR {
				t.Fatalf("independent post-settlement surface %q admits=%v, want %v", postProfile.SurfaceID, postAdmits, tc.wantDWR)
			}

			plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surface.SurfaceImplementPark}, 1)
			testutil.FailErr(t, "CompileToolPlan", err)

			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					OrchestrateCounts: func(context.Context, *api.Session) surface.ImplementSessionState {
						return tc.counts
					},
				},
				Projection: ProjectionDeps{
					AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				},
				Closeout: CloseoutDeps{
					RejectFmt: rejectFmt,
				},
			})
			st := &promptLoopTurnState{
				coordinatorFrame:    inject.CoordinatorTurnFrame{RunContext: tc.runCtx},
				turnToolPlan:        plan,
				turnImplState:       tc.fullState,
				turnImplStateLoaded: true,
			}
			baseTC := tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
				Turn: tools.InvocationTurn{
					TurnSurfaceID: surface.SurfaceImplementPark,
					TurnToolPlan:  plan,
				},
			}
			out, execErr := loop.Batch.executeToolCallsInTurn(
				t.Context(), sess, sess.ID,
				[]api.ToolCall{{ID: "c-write", Name: "write", Args: map[string]any{"path": "src/a.go", "content": "x"}}},
				baseTC, tc.history, "go", "", surface.SurfaceImplementPark, st,
			)
			testutil.FailErr(t, "executeToolCallsInTurn", execErr)

			var body string
			for _, msg := range out.history {
				if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "c-write" {
					body = msg.Content
					break
				}
			}
			if !strings.Contains(body, "Code: COORDINATOR_ORCHESTRATE_WRITE_DENIED") {
				t.Fatalf("missing COORDINATOR_ORCHESTRATE_WRITE_DENIED:\n%s", body)
			}
			hasReturnClause := strings.Contains(body, "You work directly again when no worker is running and no result is waiting.")
			if hasReturnClause != postAdmits {
				t.Fatalf("delivered refusal return clause=%v disagrees with independent post-settlement surface %q (admits=%v):\n%s",
					hasReturnClause, postProfile.SurfaceID, postAdmits, body)
			}
		})
	}
}

// offerSequence drives one session through tool joins and returns the tool
// names of every request, plus the ledger's standing record at the end.
type offerSequence struct {
	sess    *api.Session
	profile string
	metas   []tools.ToolMeta
	ledger  *turnload.Ledger
	jobs    bool
	last    *modelcall.PromptProvenance
}

func (o *offerSequence) loop() *PromptLoop {
	return NewPromptLoop(PromptLoopDeps{Context: ContextDeps{
		Policy:      registryTestPolicy{metas: o.metas},
		LoadedTools: o.ledger.Active,
		OfferOrder:  o.ledger.OfferOrder,
		LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
			return toolcontract.ResourcePresence{CommandJobs: o.jobs}
		},
	}})
}

func (o *offerSequence) request(t *testing.T) ([]string, []string) {
	t.Helper()
	turn, err := o.loop().Context.coordinatorToolsForTurn(context.Background(), o.sess, o.profile, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "project request tools", err)
	sent := modelcall.BuildPromptProvenance(nil, turn.Metas, o.sess.ID, o.profile, "turn")
	sent.ToolSelection = turn.selection
	if o.last != nil {
		previous := map[string]modelcall.PromptSourceEntry{}
		for _, src := range o.last.Sources {
			previous[src.SourceID] = src
		}
		changes := sent.ToolSelection.TransitionReceipts(o.last.ToolSelection, previous, sent.Sources)
		if len(changes) != len(sent.Sources)-len(previous) {
			t.Fatalf("tool joins do not match the recorded transitions: %v", changes)
		}
		for _, change := range changes {
			if _, prior := previous[change.SourceID]; prior || !slices.ContainsFunc(sent.Sources, change.Covers) ||
				(change.Reason != string(modelcall.ToolActivation) && change.Reason != string(modelcall.ToolResource)) {
				t.Fatalf("unexpected offer transition: %+v", change)
			}
		}
	}
	o.last = sent
	return namesOf(turn.Metas), turn.Plan.DeferredNames()
}

// assertJoinsAppend loads every loadable tool one at a time, in reverse name
// order so a name sort would insert each mid-list, with a live job appearing
// halfway. Each request's tools must extend the previous request's, and a
// restored session must offer the last request's order.
func assertJoinsAppend(t *testing.T, o *offerSequence) {
	t.Helper()
	prev, loadable := o.request(t)
	if len(loadable) < 2 {
		t.Fatalf("fixture offers too few loadable tools: %v", loadable)
	}
	slices.Sort(loadable)
	slices.Reverse(loadable)
	for i, name := range loadable {
		if i == len(loadable)/2 {
			o.jobs = true
		}
		o.ledger.Activate(o.sess.ID, []string{name}, "need "+name)
		next, _ := o.request(t)
		if len(next) < len(prev) || !slices.Equal(next[:len(prev)], prev) {
			t.Fatalf("loading %s rewrote the offered prefix:\nbefore %v\nafter  %v", name, prev, next)
		}
		if !slices.Contains(next, name) {
			t.Fatalf("loaded %s is not offered: %v", name, next)
		}
		prev = next
	}

	recorded := o.ledger.Standing(o.sess.ID)
	o.ledger = turnload.NewLedger()
	o.ledger.Restore(o.sess.ID, recorded, nil)
	o.ledger.BeginUndecidedTurn(o.sess.ID, turnload.TurnOpening{Loadable: loadable})
	restored, _ := o.request(t)
	if !slices.Equal(restored, prev) {
		t.Fatalf("restored session reordered its tools:\nbefore %v\nafter  %v", prev, restored)
	}
}

func TestJoinedToolsExtendTheOfferedPrefix(t *testing.T) {
	t.Run("coordinator", func(t *testing.T) {
		catalog, err := surfacecatalog.Load()
		testutil.FailErr(t, "load coordinator surfaces", err)
		seen := map[string]bool{}
		var metas []tools.ToolMeta
		for _, surfaceID := range catalog.SurfaceIDs() {
			row, _ := catalog.Surface(surfaceID)
			for _, name := range slices.Concat(row.FloorTools(), row.LoadableTools()) {
				if !seen[name] {
					seen[name] = true
					metas = append(metas, tools.ToolMeta{Name: name})
				}
			}
		}
		assertJoinsAppend(t, &offerSequence{
			sess:    &api.Session{ID: "coordinator", AgentType: prompts.CoordinatorProfileID, WorkspacePath: t.TempDir(), Posture: api.SessionPostureBuild},
			profile: prompts.CoordinatorProfileID,
			metas:   metas,
			ledger:  turnload.NewLedger(),
		})
	})
	t.Run("worker", func(t *testing.T) {
		metas := []tools.ToolMeta{{Name: "command"}, {Name: "edit"}}
		for _, name := range []string{"alpha_lookup", "command_output", "command_stop", "git_commit", "scan_query", "web_search"} {
			metas = append(metas, tools.ToolMeta{Name: name, Deferred: true})
		}
		assertJoinsAppend(t, &offerSequence{
			sess:    &api.Session{ID: "worker", ParentSessionID: "coordinator"},
			profile: "implementer",
			metas:   metas,
			ledger:  turnload.NewLedger(),
		})
	})
}

type stubWorkerPolicy struct {
	toolpolicytest.NoProjectRules
	metas        []tools.ToolMeta
	writeVisible bool
}

func (s stubWorkerPolicy) ListForPrompt(_ context.Context, _ *api.Session, _ string) []tools.ToolMeta {
	out := make([]tools.ToolMeta, len(s.metas))
	copy(out, s.metas)
	return out
}

func (s stubWorkerPolicy) EvaluateInvoke(_ context.Context, _ *api.Session, _ string, _ map[string]any) error {
	return nil
}

func (s stubWorkerPolicy) IsOperationVisible(_ context.Context, _ *api.Session, toolName string) bool {
	if toolName == "write" {
		return s.writeVisible
	}
	for _, m := range s.metas {
		if m.Name == toolName {
			return true
		}
	}
	return false
}

func (s stubWorkerPolicy) IsScratchWriteAllowed(_ context.Context, sess *api.Session, _, _ string) bool {
	return sess != nil && sess.Mode == api.SessionModeAgent && s.writeVisible
}

func TestApplySaveAsProjectionGating(t *testing.T) {
	makeSchema := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
		}
	}
	makeTurn := func(callableReader, deferredReader bool) TurnTools {
		metas := []tools.ToolMeta{
			{Name: "command_output", ArgsSchema: makeSchema()},
			{Name: "fetch_url", ArgsSchema: makeSchema()},
			{Name: "write", ArgsSchema: makeSchema()},
		}
		if callableReader {
			metas = append(metas, tools.ToolMeta{Name: "command", ArgsSchema: makeSchema()})
		}
		deferred := map[string]map[string]any{
			"web_search": makeSchema(),
		}
		if deferredReader {
			deferred["command"] = makeSchema()
		}
		return TurnTools{Metas: metas, DeferredSchemas: deferred}
	}
	hasSaveAs := func(schema map[string]any) bool {
		props, _ := schema["properties"].(map[string]any)
		_, ok := props[scratchexport.SaveAsArgName]
		return ok
	}

	frameWithScratch := inject.CoordinatorTurnFrame{}
	frameWithScratch.Machine.Surface.SessionScratchDir = "/tmp/scratch-session"
	catReaderTable := toolreach.TableFromPrograms(func(name string) bool { return name == "cat" })
	restrictedNoReaderTable := toolreach.TableFromPrograms(func(name string) bool { return name == "echo" })

	turn := makeTurn(true, false)
	applySaveAsProjection(&turn, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, catReaderTable, false, true)
	if !hasSaveAs(turn.Metas[0].ArgsSchema) || !hasSaveAs(turn.Metas[1].ArgsSchema) {
		t.Fatalf("expected save_as projected on recall and fetch_url")
	}
	if hasSaveAs(turn.Metas[2].ArgsSchema) {
		t.Fatalf("write tool must not receive save_as")
	}
	if !hasSaveAs(turn.DeferredSchemas["web_search"]) {
		t.Fatalf("deferred web_search missing save_as projection")
	}

	restrictedTurn := makeTurn(true, false)
	applySaveAsProjection(&restrictedTurn, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, restrictedNoReaderTable, false, true)
	if hasSaveAs(restrictedTurn.Metas[0].ArgsSchema) || hasSaveAs(restrictedTurn.DeferredSchemas["web_search"]) {
		t.Fatalf("callable command without an admitted file reader must withhold save_as")
	}

	nilSess := makeTurn(true, false)
	applySaveAsProjection(&nilSess, nil, frameWithScratch, catReaderTable, false, true)
	if hasSaveAs(nilSess.Metas[0].ArgsSchema) || hasSaveAs(nilSess.DeferredSchemas["web_search"]) {
		t.Fatalf("nil session must withhold save_as")
	}

	askTurn := makeTurn(true, false)
	applySaveAsProjection(&askTurn, &api.Session{Mode: api.SessionModeAsk}, frameWithScratch, catReaderTable, false, true)
	if hasSaveAs(askTurn.Metas[0].ArgsSchema) || hasSaveAs(askTurn.DeferredSchemas["web_search"]) {
		t.Fatalf("Ask mode must withhold save_as")
	}

	roWorker := makeTurn(true, false)
	applySaveAsProjection(&roWorker, &api.Session{Mode: api.SessionModeAgent, ParentSessionID: "parent-1"}, frameWithScratch, catReaderTable, true, true)
	if hasSaveAs(roWorker.Metas[0].ArgsSchema) || hasSaveAs(roWorker.DeferredSchemas["web_search"]) {
		t.Fatalf("read-only worker must withhold save_as")
	}

	deferredOnly := makeTurn(false, true)
	applySaveAsProjection(&deferredOnly, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, catReaderTable, false, true)
	if hasSaveAs(deferredOnly.Metas[0].ArgsSchema) || hasSaveAs(deferredOnly.DeferredSchemas["web_search"]) {
		t.Fatalf("deferred-only reader must not satisfy callable reader requirement")
	}

	deferredOnly.Metas = append(deferredOnly.Metas, tools.ToolMeta{Name: "command", ArgsSchema: makeSchema()})
	delete(deferredOnly.DeferredSchemas, "command")
	applySaveAsProjection(&deferredOnly, &api.Session{Mode: api.SessionModeAgent}, frameWithScratch, catReaderTable, false, true)
	if !hasSaveAs(deferredOnly.Metas[0].ArgsSchema) || !hasSaveAs(deferredOnly.DeferredSchemas["web_search"]) {
		t.Fatalf("expected save_as projected after valid reader activation")
	}

	noScratch := makeTurn(true, false)
	applySaveAsProjection(&noScratch, &api.Session{Mode: api.SessionModeAgent}, inject.CoordinatorTurnFrame{}, catReaderTable, false, true)
	if hasSaveAs(noScratch.Metas[0].ArgsSchema) {
		t.Fatalf("missing scratch must withhold save_as")
	}
}

// The recorded offer is the one the request carries, with and without save_as,
// and a turn that gains or loses the option says why the schema changed.
func TestSaveAsOfferIsRecordedAsDispatched(t *testing.T) {
	input := tools.ToolMeta{Name: "fetch_url", ArgsSchema: map[string]any{
		"type": "object", "properties": map[string]any{"url": map[string]any{"type": "string"}},
	}}
	project := func(writeAllowed bool) *modelcall.PromptProvenance {
		selection := modelcall.ToolSelection{}
		selection.Decide(input, input, modelcall.ToolSurface, "", nil)
		turn := TurnTools{selection: selection, Metas: []tools.ToolMeta{input, {Name: "command", ArgsSchema: map[string]any{"type": "object"}}}}
		frame := inject.CoordinatorTurnFrame{}
		frame.Machine.Surface.SessionScratchDir = "/tmp/scratch-session"
		reader := toolreach.TableFromPrograms(func(name string) bool { return name == "cat" })
		applySaveAsProjection(&turn, &api.Session{Mode: api.SessionModeAgent}, frame, reader, false, writeAllowed)
		prov := modelcall.BuildPromptProvenance(nil, turn.Metas, "session", "coordinator", "same")
		prov.ToolSelection = turn.selection
		return prov
	}
	source := func(prov *modelcall.PromptProvenance) modelcall.PromptSourceEntry {
		for _, src := range prov.Sources {
			if src.SourceID == "tool:fetch_url" {
				return src
			}
		}
		t.Fatal("the request carries no fetch_url source")
		return modelcall.PromptSourceEntry{}
	}
	for _, allowed := range []bool{true, false} {
		from, to := project(allowed), project(!allowed)
		before := source(from)
		if recorded := from.ToolSelection["tool:fetch_url"].Offered; recorded != before.ContentDigest {
			t.Fatalf("save_as offered=%t: recorded offer %x is not the dispatched %x", allowed, recorded, before.ContentDigest)
		}
		got := to.ToolSelection.TransitionReceipts(from.ToolSelection, map[string]modelcall.PromptSourceEntry{before.SourceID: before}, to.Sources)
		if len(got) != 1 || got[0].SourceID != before.SourceID || got[0].Reason != string(modelcall.ToolSaveAs) {
			t.Fatalf("save_as offered=%t: transition receipts = %+v", allowed, got)
		}
	}
}

func TestWorkerTurnPlanSaveAsWithheldWhenWritesDenied(t *testing.T) {
	makeSchema := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
		}
	}
	hasSaveAs := func(metas []tools.ToolMeta, name string) bool {
		for _, m := range metas {
			if m.Name == name {
				props, _ := m.ArgsSchema["properties"].(map[string]any)
				_, ok := props[scratchexport.SaveAsArgName]
				return ok
			}
		}
		return false
	}

	frame := inject.CoordinatorTurnFrame{}
	frame.Machine.Surface.SessionScratchDir = t.TempDir()
	workerSess := &api.Session{
		ID:              "worker-1",
		ParentSessionID: "parent-1",
		Mode:            api.SessionModeAgent,
		AgentType:       "reviewer",
	}

	deniedPolicy := stubWorkerPolicy{
		metas: []tools.ToolMeta{
			{Name: "command_output", ArgsSchema: makeSchema()},
			{Name: "fetch_url", ArgsSchema: makeSchema()},
			{Name: "command", ArgsSchema: makeSchema()},
			{Name: "web_search", Deferred: true, ArgsSchema: makeSchema()},
		},
		writeVisible: false,
	}
	catReach := func(context.Context, string, string) *toolreach.ProgramTable {
		return toolreach.TableFromPrograms(func(name string) bool { return name == "cat" })
	}
	pcDenied := &promptContext{Deps: ContextDeps{Policy: deniedPolicy, ProgramReach: catReach}}
	turnDenied, err := pcDenied.coordinatorToolsForTurn(context.Background(), workerSess, "reviewer", nil, 0, 10, frame, &promptLoopTurnState{})
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (denied writes): %v", err)
	}
	if hasSaveAs(turnDenied.Metas, "command_output") || hasSaveAs(turnDenied.Metas, "fetch_url") {
		t.Fatalf("Agent-mode worker with reader but denied writes must NOT project save_as on callable tools")
	}
	if props, _ := turnDenied.DeferredSchemas["web_search"]["properties"].(map[string]any); props[scratchexport.SaveAsArgName] != nil {
		t.Fatalf("Agent-mode worker with reader but denied writes must NOT project save_as on deferred tools")
	}

	offered := map[string]map[string]any{}
	for _, m := range turnDenied.Metas {
		offered[m.Name] = m.ArgsSchema
	}
	scratchDir := frame.Machine.Surface.SessionScratchDir
	metaDir := t.TempDir()
	svc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil)
	staleTC := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-worker-stale"},
		Identity:   tools.InvocationIdentity{SessionID: workerSess.ID, MessageID: "m1", ToolCallID: "c1"},
		Turn:       tools.InvocationTurn{TurnOfferedToolSchemas: offered},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			ScratchExport:               svc,
			AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
		},
	}
	var rej *toolrejection.ToolReject
	if _, _, err := tools.PreflightSaveAs(context.Background(), staleTC, "fetch_url", "out.txt"); !errors.As(err, &rej) || rej.Code != policycode.ScratchExportWriteDenied {
		t.Fatalf("stale/unoffered save_as err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}

	writablePolicy := stubWorkerPolicy{
		metas: []tools.ToolMeta{
			{Name: "command_output", ArgsSchema: makeSchema()},
			{Name: "fetch_url", ArgsSchema: makeSchema()},
			{Name: "command", ArgsSchema: makeSchema()},
			{Name: "write", ArgsSchema: makeSchema()},
		},
		writeVisible: true,
	}
	pcWritable := &promptContext{Deps: ContextDeps{Policy: writablePolicy, ProgramReach: catReach}}
	roState := &promptLoopTurnState{}
	roState.roundReadOnly = true
	turnRO, err := pcWritable.coordinatorToolsForTurn(context.Background(), workerSess, "implementer", nil, 0, 10, frame, roState)
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (roundReadOnly): %v", err)
	}
	if hasSaveAs(turnRO.Metas, "command_output") || hasSaveAs(turnRO.Metas, "fetch_url") {
		t.Fatalf("roundReadOnly worker must withhold save_as even when write meta is present")
	}

	turnAllowed, err := pcWritable.coordinatorToolsForTurn(context.Background(), workerSess, "implementer", nil, 0, 10, frame, &promptLoopTurnState{})
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (writable): %v", err)
	}
	if !hasSaveAs(turnAllowed.Metas, "command_output") || !hasSaveAs(turnAllowed.Metas, "fetch_url") {
		t.Fatalf("writable Agent-mode worker with callable reader should project save_as")
	}
}

type stubScratchWritePolicy struct {
	stubWorkerPolicy
	allowProfile map[string]bool
}

func (s stubScratchWritePolicy) IsScratchWriteAllowed(ctx context.Context, sess *api.Session, profileID, _ string) bool {
	if sess == nil || sess.Mode != api.SessionModeAgent {
		return false
	}
	if !s.allowProfile[profileID] {
		return false
	}
	return s.IsOperationVisible(ctx, sess, "write")
}

func TestWorkerTurnPlanSaveAsRespectsProfileAuthorityDeferredWriteAndPythonReader(t *testing.T) {
	makeSchema := func() map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query": map[string]any{"type": "string"},
			},
		}
	}
	hasSaveAs := func(metas []tools.ToolMeta, name string) bool {
		for _, m := range metas {
			if m.Name == name {
				props, _ := m.ArgsSchema["properties"].(map[string]any)
				_, ok := props[scratchexport.SaveAsArgName]
				return ok
			}
		}
		return false
	}

	frame := inject.CoordinatorTurnFrame{}
	frame.Machine.Surface.SessionScratchDir = t.TempDir()
	workerSess := &api.Session{
		ID:              "worker-profile-authority",
		ParentSessionID: "parent-1",
		Mode:            api.SessionModeAgent,
		AgentType:       "explorer",
	}
	baseMetas := []tools.ToolMeta{
		{Name: "command_output", ArgsSchema: makeSchema()},
		{Name: "python", ArgsSchema: makeSchema()},
		{Name: "web_search", Deferred: true, ArgsSchema: makeSchema()},
	}

	// 1. Read-only profile withholds save_as even when IsOperationVisible("write") is true,
	// and wrapTurnScratchWriteAuthorizer refuses stale save_as even without TurnOfferedToolSchemas.
	roPolicy := stubScratchWritePolicy{
		stubWorkerPolicy: stubWorkerPolicy{metas: baseMetas, writeVisible: true},
		allowProfile:     map[string]bool{"explore_readonly": false},
	}
	turnRO, err := (&promptContext{Deps: ContextDeps{Policy: roPolicy}}).coordinatorToolsForTurn(
		context.Background(), workerSess, "explore_readonly", nil, 0, 10, frame, &promptLoopTurnState{},
	)
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (explore_readonly): %v", err)
	}
	if hasSaveAs(turnRO.Metas, "command_output") {
		t.Fatalf("read-only profile must withhold save_as on callable recall even when IsOperationVisible is true")
	}
	if props, _ := turnRO.DeferredSchemas["web_search"]["properties"].(map[string]any); props[scratchexport.SaveAsArgName] != nil {
		t.Fatalf("read-only profile must withhold save_as on deferred web_search")
	}
	staleTC := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-ro-stale"},
		Identity:   tools.InvocationIdentity{SessionID: workerSess.ID, Agent: "explorer"},
		Host: tools.InvocationHost{
			SessionScratchDir:           frame.Machine.Surface.SessionScratchDir,
			SessionScratchExportMetaDir: t.TempDir(),
			ScratchExport:               scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil),
			AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
		},
	}
	wrapTurnScratchWriteAuthorizer(roPolicy, workerSess, &staleTC)
	var rej *toolrejection.ToolReject
	if _, _, err := tools.PreflightSaveAs(context.Background(), staleTC, "command_output", "stale.json"); !errors.As(err, &rej) || rej.Code != policycode.ScratchExportWriteDenied {
		t.Fatalf("stale save_as on explore_readonly err = %v, want SCRATCH_EXPORT_WRITE_DENIED", err)
	}

	// 2. Writable profile with Python-only reader (no command tool) projects save_as.
	rwPolicy := stubScratchWritePolicy{
		stubWorkerPolicy: stubWorkerPolicy{metas: baseMetas, writeVisible: true},
		allowProfile:     map[string]bool{"implement": true},
	}
	turnRW, err := (&promptContext{Deps: ContextDeps{Policy: rwPolicy}}).coordinatorToolsForTurn(
		context.Background(), workerSess, "implement", nil, 0, 10, frame, &promptLoopTurnState{},
	)
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (implement python-only): %v", err)
	}
	if !hasSaveAs(turnRW.Metas, "command_output") {
		t.Fatalf("writable profile with python-only reader should project save_as on recall")
	}
	if props, _ := turnRW.DeferredSchemas["web_search"]["properties"].(map[string]any); props[scratchexport.SaveAsArgName] == nil {
		t.Fatalf("writable profile with python-only reader should project save_as on deferred web_search")
	}

	// 3. Unresolved / unsupported policy (lacking ScratchWriteAuthority) and nil policy
	// both fail closed at projection AND runtime execution.
	unsupportedPol := stubUnsupportedWorkerPolicy{metas: baseMetas}
	turnUnresolved, err := (&promptContext{Deps: ContextDeps{Policy: unsupportedPol}}).coordinatorToolsForTurn(
		context.Background(), workerSess, "implement", nil, 0, 10, frame, &promptLoopTurnState{},
	)
	if err != nil {
		t.Fatalf("coordinatorToolsForTurn (unsupported policy): %v", err)
	}
	if hasSaveAs(turnUnresolved.Metas, "command_output") {
		t.Fatalf("unsupported policy without ScratchWriteAuthority must fail closed")
	}
	for _, tcCase := range []struct {
		name string
		pol  toolpolicy.Engine
	}{
		{name: "nil policy", pol: nil},
		{name: "unsupported policy", pol: unsupportedPol},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			tcFailClosed := tools.ToolContext{
				Invocation: tools.Invocation{ID: "inv-fail-closed-" + tcCase.name},
				Identity:   tools.InvocationIdentity{SessionID: workerSess.ID, Agent: "implementer"},
				Host: tools.InvocationHost{
					SessionScratchDir:           frame.Machine.Surface.SessionScratchDir,
					SessionScratchExportMetaDir: t.TempDir(),
					ScratchExport:               scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), nil),
					AuthorizeScratchWrite:       func(context.Context, scratch.Destination) error { return nil },
				},
			}
			wrapTurnScratchWriteAuthorizer(tcCase.pol, workerSess, &tcFailClosed)
			var failRej *toolrejection.ToolReject
			if _, _, err := tools.PreflightSaveAs(context.Background(), tcFailClosed, "command_output", "fail.json"); !errors.As(err, &failRej) || failRej.Code != policycode.ScratchExportWriteDenied {
				t.Fatalf("%s err = %v, want SCRATCH_EXPORT_WRITE_DENIED", tcCase.name, err)
			}
		})
	}
}

type stubUnsupportedWorkerPolicy struct {
	toolpolicytest.NoProjectRules
	metas []tools.ToolMeta
}

func (s stubUnsupportedWorkerPolicy) ListForPrompt(_ context.Context, _ *api.Session, _ string) []tools.ToolMeta {
	return s.metas
}

func (s stubUnsupportedWorkerPolicy) EvaluateInvoke(_ context.Context, _ *api.Session, _ string, _ map[string]any) error {
	return nil
}

// surfaceRecordingLister answers scratch-write admission only for one surface
// and records every surface the policy engine asked about.
type surfaceRecordingLister struct {
	allow string
	asked *[]string
}

func (l surfaceRecordingLister) List(context.Context, platform.ToolFilter) ([]tools.ToolMeta, error) {
	return []tools.ToolMeta{{Name: "write"}}, nil
}

func (l surfaceRecordingLister) ProfileScratchWriteAllowed(_ context.Context, filter platform.ToolFilter) bool {
	*l.asked = append(*l.asked, filter.SurfaceID)
	return filter.SurfaceID == l.allow
}

// The wrapped authorizer judges every write by the turn's captured surface,
// replacing whatever surface the calling context carries, for every catalog
// surface and for a turn without one.
func TestWrapTurnScratchWriteAuthorizerPreservesCoordinatorSurface(t *testing.T) {
	cat, err := surfacecatalog.Load()
	testutil.FailErr(t, "surfacecatalog.Load", err)
	dest, err := scratch.NormalizeDestination("coord.json")
	testutil.FailErr(t, "NormalizeDestination", err)
	coordSess := &api.Session{ID: "coord-surface-preserve", Mode: api.SessionModeAgent}
	const ambient = "ambient_surface_from_caller"
	for _, turnSurface := range append(cat.SurfaceIDs(), "") {
		for _, allowed := range []string{turnSurface, ambient} {
			var asked []string
			pol := toolpolicy.NewEngine(toolpolicy.EngineDeps{ToolLister: surfaceRecordingLister{allow: allowed, asked: &asked}})
			prevCalls := 0
			tctx := tools.ToolContext{
				Turn: tools.InvocationTurn{TurnSurfaceID: turnSurface},
				Host: tools.InvocationHost{AuthorizeScratchWrite: func(context.Context, scratch.Destination) error {
					prevCalls++
					return nil
				}},
			}
			wrapTurnScratchWriteAuthorizer(pol, coordSess, &tctx)
			err := tctx.Host.AuthorizeScratchWrite(toolpolicy.WithCoordinatorSurface(t.Context(), ambient), dest)
			if len(asked) == 0 || slices.ContainsFunc(asked, func(s string) bool { return s != turnSurface }) {
				t.Fatalf("turn %q: policy asked about surfaces %q", turnSurface, asked)
			}
			wantAllowed := allowed == turnSurface
			if (err == nil) != wantAllowed || (prevCalls == 1) != wantAllowed {
				t.Fatalf("turn %q, policy allows %q: err=%v prevCalls=%d", turnSurface, allowed, err, prevCalls)
			}
		}
	}
}
