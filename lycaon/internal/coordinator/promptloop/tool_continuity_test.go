package promptloop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/policycode"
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
		Tools:  []string{"instruct_worker", "wait", "worker_history"},
		Roster: tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"rev-a": 1}},
	}
	allMetas := []tools.ToolMeta{
		{Name: "ask_user", ReadOnlyHint: true},
		{Name: "command", ReadOnlyHint: true},
		{Name: "recall", ReadOnlyHint: true},
		{Name: "request_tools", ReadOnlyHint: true},
		{Name: "web_search", ReadOnlyHint: true},
		{Name: "promote_overlay", ReadOnlyHint: false},
		{Name: "secret_generate", ReadOnlyHint: false},
		instructWorkerTestMeta(),
		{Name: "worker_history", ReadOnlyHint: true, ArgsSchema: map[string]any{"type": "object"}},
		{Name: "wait", ReadOnlyHint: true, ArgsSchema: map[string]any{"type": "object"}},
	}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
		},
		Context: ContextDeps{
			Policy:      registryTestPolicy{metas: allMetas},
			LoadedTools: ledger.Active,
			WorkerAffordances: func(context.Context, *api.Session, []api.Message) WorkerToolAffordances {
				return derived
			},
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureBuild}

	// Session never called request_tools, yet gets derived worker tools on investigate.
	turn, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "investigate turn tools", err)
	for _, name := range derived.Tools {
		if !turn.Plan.Immediate(name) || !containsMeta(turn.Metas, name) {
			t.Fatalf("derived tool %s missing from investigate turn: plan=%v metas=%v", name, turn.Plan.ImmediateNames(), namesOf(turn.Metas))
		}
	}
	if !turn.WorkerRoster.Known || turn.WorkerRoster.Rounds["rev-a"] != 1 {
		t.Fatalf("observed worker roster = %+v, want Known=true rev-a=1", turn.WorkerRoster)
	}
	// Verify instruct_worker schema preserves required worker and instructions arguments.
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
	// Verify procedure flags / Reader agree with the single final plan.
	reader, err := loop.Context.requestReader(t.Context(), sess, turn, turn.Metas)
	testutil.FailErr(t, "request reader", err)
	offeredByReader := reader.Offered()
	if !slices.Contains(offeredByReader, "instruct_worker") || !slices.Contains(offeredByReader, "worker_history") || !slices.Contains(offeredByReader, "wait") {
		t.Fatalf("reader procedure flags disagree with final plan: offered=%v", offeredByReader)
	}
	// Derived additions must NEVER be persisted into the ledger as explicit requests.
	if len(ledger.Standing(sess.ID).Tools) != 0 || ledger.Active(sess.ID) != nil {
		t.Fatalf("derived worker controls persisted into ledger: standing=%+v", ledger.Standing(sess.ID))
	}

	// Settlement clears derived additions; base investigate floor does not retain them.
	derived = WorkerToolAffordances{Roster: tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{}}}
	settled, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "settled turn tools", err)
	for _, name := range []string{"instruct_worker", "wait", "worker_history"} {
		if settled.Plan.Immediate(name) || containsMeta(settled.Metas, name) {
			t.Fatalf("derived tool %s lingered after settlement: metas=%v", name, namesOf(settled.Metas))
		}
	}

	// Restricted workflow phase (plan_stub) must NOT promote derived worker tools.
	derived = WorkerToolAffordances{Tools: []string{"instruct_worker", "wait", "worker_history"}, Roster: tools.TurnWorkerRoster{Known: true}}
	restrictedFrame := inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{RunID: "run-1", PhaseCoordinatorSurface: "plan_stub"},
	}
	restricted, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, restrictedFrame, nil)
	testutil.FailErr(t, "restricted phase tools", err)
	if restricted.Plan.Addressable("instruct_worker") || containsMeta(restricted.Metas, "instruct_worker") {
		t.Fatalf("restricted phase promoted instruct_worker: plan=%v metas=%v", restricted.Plan.AddressableNames(), namesOf(restricted.Metas))
	}

	// Observe/vet surface promotes permitted worker controls and never mutating tools.
	derived = WorkerToolAffordances{Tools: []string{"instruct_worker", "promote_overlay", "secret_generate", "wait", "worker_history"}, Roster: tools.TurnWorkerRoster{Known: true}}
	obsSess := &api.Session{ID: "s-obs", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureVet}
	obsTurn, err := loop.Context.coordinatorToolsForTurn(t.Context(), obsSess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "observe_investigate tools", err)
	if obsTurn.SurfaceID != "observe_investigate" {
		t.Fatalf("observe surface = %q, want observe_investigate", obsTurn.SurfaceID)
	}
	if !obsTurn.Plan.Immediate("instruct_worker") || !containsMeta(obsTurn.Metas, "instruct_worker") {
		t.Fatalf("observe_investigate missing derived instruct_worker: metas=%v", namesOf(obsTurn.Metas))
	}
	if obsTurn.Plan.Addressable("promote_overlay") || obsTurn.Plan.Addressable("secret_generate") {
		t.Fatalf("observe_investigate leaked non-read-only tools: %v", obsTurn.Plan.AddressableNames())
	}

	// Overlay review surface (implement_overlay_review): worker controls on floor, absent web_search uncallable.
	overlayReviewFrame := inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{RunID: "run-2", PhaseCoordinatorSurface: "implement_overlay_review"},
	}
	reviewTurn, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, overlayReviewFrame, nil)
	testutil.FailErr(t, "implement_overlay_review tools", err)
	if !reviewTurn.Plan.Immediate("instruct_worker") || !reviewTurn.Plan.Immediate("promote_overlay") {
		t.Fatalf("implement_overlay_review missing expected floor tools: %v", reviewTurn.Plan.ImmediateNames())
	}
	if reviewTurn.Plan.Addressable("web_search") || containsMeta(reviewTurn.Metas, "web_search") {
		t.Fatalf("implement_overlay_review leaked absent web_search: %v", reviewTurn.Plan.AddressableNames())
	}

	// Ask clamp must NOT promote non-Ask-allowed tools (e.g. promote_overlay).
	askSess := &api.Session{ID: "s-ask", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Mode: api.SessionModeAsk}
	askTurn, err := loop.Context.coordinatorToolsForTurn(t.Context(), askSess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "ask mode tools", err)
	if askTurn.Plan.Addressable("promote_overlay") || containsMeta(askTurn.Metas, "promote_overlay") {
		t.Fatalf("Ask clamp failed to block non-Ask-allowed promote_overlay: plan=%v metas=%v", askTurn.Plan.AddressableNames(), namesOf(askTurn.Metas))
	}
}

func TestOneResponseBatchPropagatesObservedRosterAndEnforcesExactlyOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	type workerRec struct {
		round  int64
		closed bool
	}
	workers := map[string]*workerRec{
		"w1": {round: 1}, "w2": {round: 1}, "w3": {round: 1},
		"w4": {round: 1}, "w5": {round: 1}, "w6": {round: 1},
	}
	opReceipts := map[string]map[string]any{}
	dispatchedJobs := map[string]int{}

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register instruct_worker", reg.RegisterDefinition(tools.Definition{
		Meta:     instructWorkerTestMeta(),
		Contract: toolcontract.Contract{Owner: "worker"},
		Handler: func(_ context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
			workerName, _ := args["worker"].(string)
			instructions, _ := args["instructions"].(string)
			if strings.TrimSpace(instructions) == "" {
				return "", errors.New("instructions required")
			}
			opID := "instruct_worker:" + tctx.Identity.SessionID + ":" + tctx.Identity.ToolCallID
			if prior, ok := opReceipts[opID]; ok {
				raw, _ := json.Marshal(prior)
				return string(raw), nil
			}
			w, ok := workers[workerName]
			if !ok {
				return "", fmt.Errorf("unknown worker %s", workerName)
			}
			// Revalidate observed roster from turn compilation under execution lock.
			if tctx.Turn.TurnWorkerRoster.Unreadable {
				return "", errors.New("roster_unreadable")
			}
			if tctx.Turn.TurnWorkerRoster.Known {
				expected, seen := tctx.Turn.TurnWorkerRoster.Rounds[workerName]
				if !seen {
					return "", errors.New("worker_unobserved")
				}
				if w.round != expected {
					return "", fmt.Errorf("round_changed: actual=%d expected=%d", w.round, expected)
				}
			}
			if w.closed {
				return "", errors.New("worker_closed")
			}
			w.round++
			dispatchedJobs[workerName]++
			jobID := fmt.Sprintf("job-r%d-%s", w.round, workerName)
			receipt := map[string]any{"worker": workerName, "outcome": "started", "round": w.round, "job_id": jobID}
			opReceipts[opID] = receipt
			// Simulate w6 closing mid-batch right after w5 succeeds.
			if workerName == "w5" {
				workers["w6"].closed = true
			}
			raw, _ := json.Marshal(receipt)
			return string(raw), nil
		},
	}))

	allMetas := []tools.ToolMeta{
		{Name: "command", ReadOnlyHint: true},
		{Name: "request_tools", ReadOnlyHint: true},
		instructWorkerTestMeta(),
		{Name: "worker_history", ReadOnlyHint: true, ArgsSchema: map[string]any{"type": "object"}},
	}
	sess := &api.Session{ID: "s-batch", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureBuild}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
		},
		Context: ContextDeps{
			Tools:  reg,
			Policy: registryTestPolicy{metas: allMetas},
			BuildMessages: func(context.Context, *api.Session, []api.Message, *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return []api.Message{{Role: api.MessageRoleUser, Content: "continue remaining 5"}}, nil
			},
			WorkerAffordances: func(context.Context, *api.Session, []api.Message) WorkerToolAffordances {
				return WorkerToolAffordances{
					Tools: []string{"instruct_worker", "worker_history"},
					Roster: tools.TurnWorkerRoster{
						Known:  true,
						Rounds: map[string]int64{"w1": 1, "w2": 1, "w3": 1, "w4": 1, "w5": 1, "w6": 1},
					},
				}
			},
		},
	})

	// 1. Build actual fitted provider request and inspect serialized schema + reader flags.
	st := &promptLoopTurnState{}
	req, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st)
	testutil.FailErr(t, "buildTurnRequest", err)
	if !containsMeta(req.Req.Tools, "instruct_worker") || !slices.Contains(st.reader.Offered(), "instruct_worker") {
		t.Fatalf("fitted request missing instruct_worker: tools=%v reader=%v", namesOf(req.Req.Tools), st.reader.Offered())
	}
	st.turnToolPlan = req.ToolPlan
	st.turnWorkerRoster = req.WorkerRoster

	// 2. Execute ONE coordinator response batch containing:
	// - 5 valid directions (w1..w5),
	// - 1 repeated operation ID (call-1 for w1),
	// - 1 rejected sibling (missing instructions),
	// - 1 closed mid-batch worker (w6),
	// - 1 stale newer-round direction (call-stale for w1 after w1 moved to round 2).
	batchCalls := []api.ToolCall{
		{ID: "call-1", Name: "instruct_worker", Args: map[string]any{"worker": "w1", "instructions": "audit gap 1"}},
		{ID: "call-2", Name: "instruct_worker", Args: map[string]any{"worker": "w2", "instructions": "audit gap 2"}},
		{ID: "call-3", Name: "instruct_worker", Args: map[string]any{"worker": "w3", "instructions": "audit gap 3"}},
		{ID: "call-4", Name: "instruct_worker", Args: map[string]any{"worker": "w4", "instructions": "audit gap 4"}},
		{ID: "call-5", Name: "instruct_worker", Args: map[string]any{"worker": "w5", "instructions": "audit gap 5"}},
		{ID: "call-1", Name: "instruct_worker", Args: map[string]any{"worker": "w1", "instructions": "audit gap 1"}},
		{ID: "call-bad", Name: "instruct_worker", Args: map[string]any{"worker": "w2"}},
		{ID: "call-6-closed", Name: "instruct_worker", Args: map[string]any{"worker": "w6", "instructions": "too late"}},
		{ID: "call-stale", Name: "instruct_worker", Args: map[string]any{"worker": "w1", "instructions": "stale round 1"}},
	}
	baseToolCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
	}
	outcome, err := loop.Batch.executeToolCallsInTurn(ctx, sess, sess.ID, batchCalls, baseToolCtx, nil, "continue", "asst-1", req.SurfaceID, st)
	testutil.FailErr(t, "executeToolCallsInTurn", err)

	// Verify exactly-once dispatch for w1..w5 and zero for w6.
	for i := 1; i <= 5; i++ {
		name := fmt.Sprintf("w%d", i)
		if dispatchedJobs[name] != 1 || workers[name].round != 2 {
			t.Fatalf("%s dispatched=%d round=%d, want 1 and round 2", name, dispatchedJobs[name], workers[name].round)
		}
	}
	if dispatchedJobs["w6"] != 0 {
		t.Fatalf("closed w6 dispatched %d times, want 0", dispatchedJobs["w6"])
	}
	// Verify rejected sibling, closed w6, and stale w1 failed without rolling back admitted siblings.
	byCall := map[string]*api.ToolResult{}
	for _, msg := range outcome.history {
		if msg.ToolResult != nil {
			byCall[msg.ToolResult.ToolCallID] = msg.ToolResult
		}
	}
	if byCall["call-bad"] == nil || byCall["call-bad"].Outcome == api.ToolResultOutcomeCompleted {
		t.Fatalf("rejected sibling should fail: %+v", byCall["call-bad"])
	}
	if byCall["call-6-closed"] == nil || !strings.Contains(byCall["call-6-closed"].Content, "worker_closed") {
		t.Fatalf("closed w6 result = %+v", byCall["call-6-closed"])
	}
	if byCall["call-stale"] == nil || !strings.Contains(byCall["call-stale"].Content, "round_changed") {
		t.Fatalf("stale w1 result = %+v", byCall["call-stale"])
	}
}

func TestFailedAffordanceReadBlocksStandingInstructWorkerInBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dispatched := 0
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register instruct_worker", reg.RegisterDefinition(tools.Definition{
		Meta:     instructWorkerTestMeta(),
		Contract: toolcontract.Contract{Owner: "worker"},
		Handler: func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
			if tctx.Turn.TurnWorkerRoster.Unreadable {
				return "", errors.New("roster_unreadable")
			}
			dispatched++
			return `{"outcome":"started"}`, nil
		},
	}))
	allMetas := []tools.ToolMeta{
		{Name: "command", ReadOnlyHint: true},
		{Name: "request_tools", ReadOnlyHint: true},
		instructWorkerTestMeta(),
		{Name: "worker_history", ReadOnlyHint: true, ArgsSchema: map[string]any{"type": "object"}},
	}
	sess := &api.Session{ID: "s-unreadable", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureBuild}
	standingLedger := turnload.NewLedger()
	standingLedger.BeginTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: "u1",
		Immediate:        []string{"command", "request_tools"},
		Loadable:         []string{"instruct_worker", "worker_history"},
		Authorized:       []string{"command", "instruct_worker", "request_tools", "worker_history"},
		Boundary:         turnload.Boundary{Cache: turnload.CacheCold, Reason: turnload.ColdFirstTurn},
	}, turnload.Decision{})
	standingLedger.Activate(sess.ID, []string{"instruct_worker"}, "continue work")
	unreadableLoop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
		},
		Context: ContextDeps{
			Tools:       reg,
			Policy:      registryTestPolicy{metas: allMetas},
			LoadedTools: standingLedger.Active,
			BuildMessages: func(context.Context, *api.Session, []api.Message, *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, nil
			},
			WorkerAffordances: func(context.Context, *api.Session, []api.Message) WorkerToolAffordances {
				return WorkerToolAffordances{Roster: tools.TurnWorkerRoster{Unreadable: true}}
			},
		},
	})
	stUnreadable := &promptLoopTurnState{}
	reqUnreadable, err := unreadableLoop.Model.buildTurnRequest(ctx, sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, stUnreadable)
	testutil.FailErr(t, "buildTurnRequest unreadable", err)
	if !reqUnreadable.WorkerRoster.Unreadable {
		t.Fatalf("expected Unreadable roster on failed affordance read: %+v", reqUnreadable.WorkerRoster)
	}
	stUnreadable.turnToolPlan = reqUnreadable.ToolPlan
	stUnreadable.turnWorkerRoster = reqUnreadable.WorkerRoster
	baseToolCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
	}
	unreadableOutcome, err := unreadableLoop.Batch.executeToolCallsInTurn(ctx, sess, sess.ID, []api.ToolCall{
		{ID: "call-unreadable", Name: "instruct_worker", Args: map[string]any{"worker": "w2", "instructions": "blind steer"}},
	}, baseToolCtx, nil, "continue", "asst-2", reqUnreadable.SurfaceID, stUnreadable)
	testutil.FailErr(t, "executeToolCallsInTurn unreadable", err)
	if dispatched != 0 {
		t.Fatalf("failed affordance read dispatched an unobserved round: %d", dispatched)
	}
	foundUnreadableErr := false
	for _, msg := range unreadableOutcome.history {
		if msg.ToolResult != nil && msg.ToolResult.ToolCallID == "call-unreadable" && strings.Contains(msg.ToolResult.Content, "roster_unreadable") {
			foundUnreadableErr = true
		}
	}
	if !foundUnreadableErr {
		t.Fatalf("expected roster_unreadable refusal in outcome history: %+v", unreadableOutcome.history)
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

	// 1. Before fresh reconciliation, restore must not confer active authority.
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

	// 2. After fresh reconciliation revokes instruct_worker, schema and execution are refused.
	ledger.ReconcileCatalog("s1", "opening", turnload.Surface{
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
	if !slices.Contains(inv.facts.Codes, policycode.ToolNotOffered) {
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
	deferredRefusal := loop.Tools.rejectToolOccurrence(t.Context(), sess, api.ToolCall{Name: "instruct_worker"}, tctx, policycode.ToolNotOffered, nil)
	deferredTR := toolrejection.AsToolReject(deferredRefusal)
	if deferredTR == nil || deferredTR.Data["tool_loadable"] != true {
		t.Fatalf("legal deferred tool must get load-and-retry path: %+v", deferredRefusal)
	}

	// Illegal / unknown tool name -> tool_loadable == false.
	illegalRefusal := loop.Tools.rejectToolOccurrence(t.Context(), sess, api.ToolCall{Name: "totally_illegal_tool"}, tctx, policycode.ToolNotOffered, nil)
	illegalTR := toolrejection.AsToolReject(illegalRefusal)
	if illegalTR == nil || illegalTR.Data["tool_loadable"] != false {
		t.Fatalf("illegal tool name must not get load-and-retry path: %+v", illegalRefusal)
	}
}
