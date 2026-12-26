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
	"github.com/lycaon/lycaon/internal/rules"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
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

type workerToolPlanTestLister struct {
	metas      []tools.ToolMeta
	lastFilter platform.ToolFilter
}

func (l *workerToolPlanTestLister) Invoke(context.Context, string, map[string]any, tools.ToolContext) (string, error) {
	return "", nil
}

func (l *workerToolPlanTestLister) List(_ context.Context, filter platform.ToolFilter) ([]tools.ToolMeta, error) {
	l.lastFilter = filter
	return l.metas, nil
}

type allowAllRules struct{}

func (allowAllRules) Evaluate(context.Context, rules.EvalContext) (*rules.RuleOutcome, error) {
	return &rules.RuleOutcome{Allowed: true}, nil
}

func testWorkerSessionAndMetas() (*api.Session, []tools.ToolMeta) {
	return &api.Session{
		ID:              "worker-1",
		ParentSessionID: "coord-1",
		ProjectID:       "proj-1",
		AgentType:       "implementer",
		WorkspacePath:   "/tmp/project",
	}, []tools.ToolMeta{
		{Name: "read"},
		{Name: "write"},
		{Name: "complete_leg"},
	}
}

func TestWorkerToolListingRootCountFailureStopsAndRecovers(t *testing.T) {
	workerSess, metas := testWorkerSessionAndMetas()
	readErr := errors.New("project root read failed")
	rootCalls := 0
	failOnce := true
	reconcileCalls := 0
	standing := map[string]bool{"write": true}

	lister := &workerToolPlanTestLister{metas: metas}
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister: lister,
		Rules:      allowAllRules{},
		ProjectRootCount: func(context.Context, *api.Session) (int, error) {
			t.Fatal("ListForPrompt should reuse the request root count instead of re-reading")
			return 0, nil
		},
	})
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: policy,
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				rootCalls++
				if failOnce {
					failOnce = false
					return 0, readErr
				}
				return 2, nil
			},
			ReconcileStandingTools: func(_ context.Context, _ *api.Session, offered []tools.ToolMeta) {
				reconcileCalls++
				allowed := map[string]bool{}
				for _, m := range offered {
					allowed[m.Name] = true
				}
				for name := range standing {
					if !allowed[name] {
						delete(standing, name)
					}
				}
			},
		},
	})

	_, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if !errors.Is(err, readErr) {
		t.Fatalf("first attempt err = %v, want %v", err, readErr)
	}
	if reconcileCalls != 0 {
		t.Fatalf("ReconcileStandingTools called %d times on error, want 0", reconcileCalls)
	}
	if !standing["write"] {
		t.Fatal("standing tool was withdrawn on root count read failure")
	}
	if rootCalls != 1 {
		t.Fatalf("first attempt rootCalls = %d, want 1", rootCalls)
	}

	cand, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if err != nil {
		t.Fatalf("second attempt err = %v, want nil", err)
	}
	if reconcileCalls != 1 {
		t.Fatalf("ReconcileStandingTools called %d times after retry, want 1", reconcileCalls)
	}
	if rootCalls != 2 {
		t.Fatalf("total rootCalls = %d, want 2 (1 per request)", rootCalls)
	}
	if lister.lastFilter.ProjectRootCount != 2 || lister.lastFilter.Rootless {
		t.Fatalf("filter = %+v, want ProjectRootCount=2 Rootless=false", lister.lastFilter)
	}
	if !containsMeta(cand.turnTools, "read") || !containsMeta(cand.turnTools, "write") || !containsMeta(cand.turnTools, "complete_leg") {
		t.Fatalf("retry tools = %v, want read, write, complete_leg", namesOf(cand.turnTools))
	}
}

func TestWorkerToolListingCaptureFactsFailureStopsAndRecovers(t *testing.T) {
	workerSess, metas := testWorkerSessionAndMetas()
	captureErr := errors.New("workflow facts read failed")
	failOnce := true
	reconcileCalls := 0
	standing := map[string]bool{"write": true}

	lister := &workerToolPlanTestLister{metas: metas}
	policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
		ToolLister: lister,
		Rules:      allowAllRules{},
		Workflows: func(context.Context, string) (toolpolicy.WorkflowSnapshot, error) {
			if failOnce {
				failOnce = false
				return toolpolicy.WorkflowSnapshot{}, captureErr
			}
			return toolpolicy.WorkflowSnapshot{}, nil
		},
	})
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: policy,
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				return 1, nil
			},
			ReconcileStandingTools: func(_ context.Context, _ *api.Session, offered []tools.ToolMeta) {
				reconcileCalls++
				allowed := map[string]bool{}
				for _, m := range offered {
					allowed[m.Name] = true
				}
				for name := range standing {
					if !allowed[name] {
						delete(standing, name)
					}
				}
			},
		},
	})

	_, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if !errors.Is(err, captureErr) {
		t.Fatalf("first attempt err = %v, want %v", err, captureErr)
	}
	if reconcileCalls != 0 {
		t.Fatalf("ReconcileStandingTools called %d times on capture error, want 0", reconcileCalls)
	}
	if !standing["write"] {
		t.Fatal("standing tool was withdrawn on capturePolicyFacts failure")
	}

	cand, _, err := loop.Model.buildTurnCandidate(
		t.Context(), workerSess, workerSess.ID, nil, nil, "implementer", 0, 5, false,
		inject.CoordinatorTurnFrame{}, &promptLoopTurnState{},
		func(*api.Session) map[string]bool { return standing },
	)
	if err != nil {
		t.Fatalf("second attempt err = %v, want nil", err)
	}
	if reconcileCalls != 1 {
		t.Fatalf("ReconcileStandingTools called %d times after retry, want 1", reconcileCalls)
	}
	if !containsMeta(cand.turnTools, "read") || !containsMeta(cand.turnTools, "write") || !containsMeta(cand.turnTools, "complete_leg") {
		t.Fatalf("retry tools = %v, want read, write, complete_leg", namesOf(cand.turnTools))
	}
}

func TestToolListingReadsRootCountOnceAndHonorsBoundFrame(t *testing.T) {
	workerSess, metas := testWorkerSessionAndMetas()
	t.Run("coordinator_reads_root_count_once_per_request", func(t *testing.T) {
		rootCalls := 0
		lister := &workerToolPlanTestLister{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}}}
		policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
			ToolLister: lister,
			Rules:      allowAllRules{},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				t.Fatal("ListForPrompt should reuse the request root count")
				return 0, nil
			},
		})
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Policy: policy,
				ProjectRootCount: func(context.Context, *api.Session) (int, error) {
					rootCalls++
					return 2, nil
				},
			},
		})
		coordSess := &api.Session{ID: "coord-1", ProjectID: "proj-1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/project", Posture: api.SessionPostureBuild}
		_, err := loop.Context.coordinatorToolsForTurnWithLoaded(
			t.Context(), coordSess, prompts.CoordinatorProfileID, nil, 0, 5,
			inject.CoordinatorTurnFrame{Machine: inject.Machine{ProfileID: prompts.CoordinatorProfileID}},
			&promptLoopTurnState{}, nil,
		)
		if err != nil {
			t.Fatalf("coordinatorToolsForTurnWithLoaded: %v", err)
		}
		if rootCalls != 1 {
			t.Fatalf("coordinator rootCalls = %d, want 1", rootCalls)
		}
		if lister.lastFilter.ProjectRootCount != 2 {
			t.Fatalf("coordinator filter ProjectRootCount = %d, want 2", lister.lastFilter.ProjectRootCount)
		}
	})

	t.Run("worker_with_compiled_machine_and_ready_empty_frame_reads_real_root_count", func(t *testing.T) {
		rootCalls := 0
		lister := &workerToolPlanTestLister{metas: metas}
		policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
			ToolLister: lister,
			Rules:      allowAllRules{},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				t.Fatal("ListForPrompt should reuse the request root count")
				return 0, nil
			},
		})
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Policy: policy,
				ProjectRootCount: func(context.Context, *api.Session) (int, error) {
					rootCalls++
					return 2, nil
				},
			},
		})
		frame := inject.CoordinatorTurnFrame{Machine: inject.Machine{ProfileID: "implementer"}}
		st := &promptLoopTurnState{coordinatorFrame: frame, coordinatorFrameReady: true}
		_, err := loop.Context.coordinatorToolsForTurnWithLoaded(
			t.Context(), workerSess, "implementer", nil, 0, 5, frame, st, nil,
		)
		if err != nil {
			t.Fatalf("worker coordinatorToolsForTurnWithLoaded: %v", err)
		}
		if rootCalls != 1 {
			t.Fatalf("worker rootCalls = %d, want 1", rootCalls)
		}
		if lister.lastFilter.ProjectRootCount != 2 || lister.lastFilter.Rootless {
			t.Fatalf("worker filter = %+v, want ProjectRootCount=2 Rootless=false", lister.lastFilter)
		}
	})

	t.Run("coordinator_with_measured_zero_in_ctx_keeps_zero_without_rereading", func(t *testing.T) {
		lister := &workerToolPlanTestLister{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}}}
		policy := toolpolicy.NewEngine(toolpolicy.EngineDeps{
			ToolLister: lister,
			Rules:      allowAllRules{},
			ProjectRootCount: func(context.Context, *api.Session) (int, error) {
				t.Fatal("ListForPrompt must not re-read when frame in ctx measured zero")
				return 0, nil
			},
		})
		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Policy: policy,
				ProjectRootCount: func(context.Context, *api.Session) (int, error) {
					t.Fatal("promptloop must not re-read when frame in ctx measured zero")
					return 0, nil
				},
			},
		})
		coordSess := &api.Session{ID: "coord-zero", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild}
		frame := inject.CoordinatorTurnFrame{
			Machine:          inject.Machine{ProfileID: prompts.CoordinatorProfileID},
			ProjectRootCount: 0,
		}
		ctx := toolpolicy.WithCoordinatorTurnFrame(t.Context(), &frame)
		_, err := loop.Context.coordinatorToolsForTurnWithLoaded(
			ctx, coordSess, prompts.CoordinatorProfileID, nil, 0, 5, frame,
			&promptLoopTurnState{coordinatorFrame: frame, coordinatorFrameReady: true}, nil,
		)
		if err != nil {
			t.Fatalf("coordinator zero-root turn: %v", err)
		}
		if lister.lastFilter.ProjectRootCount != 0 || !lister.lastFilter.Rootless {
			t.Fatalf("coordinator zero-root filter = %+v, want ProjectRootCount=0 Rootless=true", lister.lastFilter)
		}
	})
}
