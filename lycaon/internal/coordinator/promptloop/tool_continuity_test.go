package promptloop

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func instructWorkerTestMeta() tools.ToolMeta {
	return tools.ToolMeta{
		Name:         "instruct_worker",
		Description:  "Instruct a reusable worker",
		ReadOnlyHint: false,
		ArgsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"worker":       map[string]any{"type": "string"},
				"instructions": map[string]any{"type": "string"},
			},
			"required": []any{"worker", "instructions"},
		},
	}
}

func TestDerivedWorkerAffordancesNeverPersistAndRespectSurfaceAndAskClamp(t *testing.T) {
	t.Parallel()
	ledger := turnload.NewLedger()
	derived := WorkerToolAffordances{
		Tools:          []string{"instruct_worker", "wait", "worker_history"},
		ObservedRounds: map[string]int64{"rev-a": 1},
	}
	allMetas := []tools.ToolMeta{
		{Name: "ask_user", ReadOnlyHint: true},
		{Name: "command", ReadOnlyHint: true},
		{Name: "recall", ReadOnlyHint: true},
		{Name: "request_tools", ReadOnlyHint: true},
		instructWorkerTestMeta(),
		{Name: "worker_history", ReadOnlyHint: true, ArgsSchema: map[string]any{"type": "object"}},
		{Name: "wait", ReadOnlyHint: true, ArgsSchema: map[string]any{"type": "object"}},
	}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy:      registryTestPolicy{metas: allMetas},
			LoadedTools: ledger.Active,
			WorkerAffordances: func(context.Context, *api.Session, []api.Message) WorkerToolAffordances {
				return derived
			},
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureBuild}

	// Session never called request_tools, yet gets instruct_worker (with worker+instructions schema), worker_history, wait on investigate.
	turn, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "investigate turn tools", err)
	for _, name := range derived.Tools {
		if !turn.Plan.Immediate(name) || !containsMeta(turn.Metas, name) {
			t.Fatalf("derived tool %s missing from investigate turn: plan=%v metas=%v", name, turn.Plan.ImmediateNames(), namesOf(turn.Metas))
		}
	}
	if turn.ObservedWorkerRounds["rev-a"] != 1 {
		t.Fatalf("observed worker rounds = %v, want rev-a=1", turn.ObservedWorkerRounds)
	}
	// Verify instruct_worker serialized schema preserves required worker and instructions arguments (no extra required model fields).
	var instMeta tools.ToolMeta
	for _, meta := range turn.Metas {
		if meta.Name == "instruct_worker" {
			instMeta = meta
		}
	}
	reqFields, _ := instMeta.ArgsSchema["required"].([]any)
	if len(reqFields) != 2 || reqFields[0] != "worker" || reqFields[1] != "instructions" {
		t.Fatalf("instruct_worker required args = %v, want [worker instructions]", reqFields)
	}
	// Derived additions must NEVER be persisted into the ledger as explicit requests.
	if len(ledger.Standing(sess.ID).Tools) != 0 || ledger.Active(sess.ID) != nil {
		t.Fatalf("derived worker controls persisted into ledger: standing=%+v", ledger.Standing(sess.ID))
	}

	// Settlement clears derived additions; base investigate floor does not retain them.
	derived = WorkerToolAffordances{}
	settled, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "settled turn tools", err)
	for _, name := range []string{"instruct_worker", "wait", "worker_history"} {
		if settled.Plan.Immediate(name) || containsMeta(settled.Metas, name) {
			t.Fatalf("derived tool %s lingered after settlement: metas=%v", name, namesOf(settled.Metas))
		}
	}

	// Restricted workflow phase (plan_stub) must NOT promote derived worker tools.
	derived = WorkerToolAffordances{Tools: []string{"instruct_worker", "wait", "worker_history"}}
	restrictedFrame := inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{RunID: "run-1", PhaseCoordinatorSurface: "plan_stub"},
	}
	restricted, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, restrictedFrame, nil)
	testutil.FailErr(t, "restricted phase tools", err)
	if restricted.Plan.Addressable("instruct_worker") || containsMeta(restricted.Metas, "instruct_worker") {
		t.Fatalf("restricted phase promoted instruct_worker: plan=%v metas=%v", restricted.Plan.AddressableNames(), namesOf(restricted.Metas))
	}

	// Ask clamp must NOT promote non-Ask-allowed tools (e.g. worker_cancel or promote_overlay).
	derived = WorkerToolAffordances{Tools: []string{"instruct_worker", "promote_overlay", "wait", "worker_cancel", "worker_history"}}
	askMetas := append(slices.Clone(allMetas), tools.ToolMeta{Name: "promote_overlay", ReadOnlyHint: false}, tools.ToolMeta{Name: "worker_cancel", ReadOnlyHint: false})
	askLoop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy:      registryTestPolicy{metas: askMetas},
			LoadedTools: ledger.Active,
			WorkerAffordances: func(context.Context, *api.Session, []api.Message) WorkerToolAffordances {
				return derived
			},
		},
	})
	askSess := &api.Session{ID: "s-ask", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Mode: api.SessionModeAsk}
	askTurn, err := askLoop.Context.coordinatorToolsForTurn(t.Context(), askSess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "ask mode tools", err)
	if askTurn.Plan.Addressable("promote_overlay") || containsMeta(askTurn.Metas, "promote_overlay") {
		t.Fatalf("Ask clamp failed to block non-Ask-allowed promote_overlay: plan=%v metas=%v", askTurn.Plan.AddressableNames(), namesOf(askTurn.Metas))
	}
}

func TestRestorationBeforeReconciliationAndRevokedPermissionBlockExecution(t *testing.T) {
	t.Parallel()
	// Warm restore has instruct_worker in the ledger.
	ledger := turnload.NewLedger()
	ledger.Restore("s1", turnload.Standing{
		Tools: []turnload.Load{{Tool: "instruct_worker", Source: turnload.SourceRequested, Need: "delegate"}},
	}, nil)

	executed := false
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register instruct_worker", reg.RegisterDefinition(tools.Definition{
		Meta:     instructWorkerTestMeta(),
		Contract: toolcontract.Contract{Owner: "worker"},
		Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			executed = true
			return "ok", nil
		},
	}))

	// 1. Before any fresh reconciliation, restoration MUST NOT confer active authority even if policy allows instruct_worker.
	allowingLoop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:       reg,
			Policy:      registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}, instructWorkerTestMeta()}},
			LoadedTools: ledger.Active,
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureBuild}
	preReconcileTurn, err := allowingLoop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "pre-reconcile turn", err)
	if containsMeta(preReconcileTurn.Metas, "instruct_worker") || preReconcileTurn.Plan.Immediate("instruct_worker") {
		t.Fatalf("unreconciled restore conferred immediate authority: metas=%v immediate=%v", namesOf(preReconcileTurn.Metas), preReconcileTurn.Plan.ImmediateNames())
	}

	// 2. After fresh reconciliation where policy revoked instruct_worker, it is omitted from Metas and Plan AND actual execution is refused.
	ledger.ReconcileCatalog("s1", turnload.Surface{
		Immediate:  []string{"command", "request_tools"},
		Loadable:   nil,
		Authorized: []string{"command", "request_tools"},
	}, "")
	revokedLoop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:       reg,
			Policy:      registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}}},
			LoadedTools: ledger.Active,
		},
	})
	turn, err := revokedLoop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "coordinatorToolsForTurn", err)
	if containsMeta(turn.Metas, "instruct_worker") || turn.Plan.Addressable("instruct_worker") {
		t.Fatalf("revoked instruct_worker survived into final plan: metas=%v addressable=%v", namesOf(turn.Metas), turn.Plan.AddressableNames())
	}

	offered := make([]string, 0, len(turn.Metas))
	for _, meta := range turn.Metas {
		offered = append(offered, meta.Name)
	}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        turn.SurfaceID,
			TurnOfferedToolNames: offered,
			TurnToolPlan:         turn.Plan,
		},
	}
	inv := revokedLoop.Tools.executeToolCall(
		t.Context(), sess, sess.ID, "continue", nil,
		api.ToolCall{ID: "call-revoked", Name: "instruct_worker", Args: map[string]any{"worker": "w1", "instructions": "go"}},
		tctx, nil, 0, "a1", api.CoordinatorRunContext{},
	)
	if executed {
		t.Fatal("revoked tool handler must never execute")
	}
	if !slices.Contains(inv.facts.Codes, "TOOL_NOT_OFFERED") {
		t.Fatalf("revoked tool execution codes = %v, want TOOL_NOT_OFFERED", inv.facts.Codes)
	}
}

func TestDeferredOutsideRosterGetsLoadPathWhileIllegalNameDoesNot(t *testing.T) {
	t.Parallel()
	loop := NewPromptLoopForTest(PromptLoopDeps{})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID}
	plan := toolsurface.Compile([]string{"command", "request_tools"}, []string{"instruct_worker", "web_search"})
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        "implement_investigate",
			TurnOfferedToolNames: []string{"command", "request_tools"},
			TurnToolPlan:         plan,
		},
	}

	// Legal deferred call outside live roster -> tool_loadable == true.
	deferredRefusal := loop.Tools.rejectToolOccurrence(t.Context(), sess, api.ToolCall{Name: "instruct_worker"}, tctx, "TOOL_NOT_OFFERED", nil)
	deferredTR := toolrejection.AsToolReject(deferredRefusal)
	if deferredTR == nil || deferredTR.Data["tool_loadable"] != true {
		t.Fatalf("legal deferred tool must get load-and-retry path: %+v", deferredRefusal)
	}

	// Illegal / unknown tool name -> tool_loadable == false.
	illegalRefusal := loop.Tools.rejectToolOccurrence(t.Context(), sess, api.ToolCall{Name: "totally_illegal_tool"}, tctx, "TOOL_NOT_OFFERED", nil)
	illegalTR := toolrejection.AsToolReject(illegalRefusal)
	if illegalTR == nil || illegalTR.Data["tool_loadable"] != false {
		t.Fatalf("illegal tool name must not get load-and-retry path: %+v", illegalRefusal)
	}
}
