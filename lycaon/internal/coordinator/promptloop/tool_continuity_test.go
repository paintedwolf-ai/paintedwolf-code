package promptloop

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// The workers that a turn was compiled with reach every call of its answer, also
// while a call of it changes them, and a failed reading reaches them as failed.
func TestEveryCallOfAnAnswerSeesTheWorkersOfItsTurn(t *testing.T) {
	t.Parallel()
	for name, observed := range map[string]tools.TurnWorkerRoster{
		"read":         {Known: true, Rounds: map[string]int64{"reader": 1, "builder": 3}},
		"no workers":   {Known: true, Rounds: map[string]int64{}},
		"not readable": {Unreadable: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			current := observed
			var seen []tools.TurnWorkerRoster
			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register command", reg.Register("command", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				seen = append(seen, tctx.Turn.TurnWorkerRoster)
				current = tools.TurnWorkerRoster{Known: true, Rounds: map[string]int64{"reader": 2}}
				return "ok", nil
			}))
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Projection: ProjectionDeps{AppendMessages: func(context.Context, string, ...api.Message) error { return nil }},
				Context: ContextDeps{
					Tools:  reg,
					Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}}},
					BuildMessages: func(context.Context, *api.Session, []api.Message, *inject.CoordinatorTurnFrame) ([]api.Message, error) {
						return []api.Message{{Role: api.MessageRoleUser, Content: "continue"}}, nil
					},
					WorkerAffordances: func(context.Context, *api.Session) WorkerToolAffordances {
						return WorkerToolAffordances{Roster: current}
					},
				},
			})
			sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureBuild}
			st := &promptLoopTurnState{}
			req, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 8, false, st)
			testutil.FailErr(t, "build the request", err)
			st.turnToolPlan, st.turnWorkerRoster = req.ToolPlan, req.WorkerRoster
			calls := []api.ToolCall{
				{ID: "call-1", Name: "command", Args: map[string]any{"command": "echo one"}},
				{ID: "call-2", Name: "command", Args: map[string]any{"command": "echo two"}},
			}
			_, err = loop.Batch.executeToolCallsInTurn(t.Context(), sess, sess.ID, calls,
				tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID}},
				nil, "continue", "asst-1", req.SurfaceID, st)
			testutil.FailErr(t, "run the calls", err)
			if len(seen) != len(calls) {
				t.Fatalf("%d calls ran, want %d", len(seen), len(calls))
			}
			for _, roster := range seen {
				if roster.Known != observed.Known || roster.Unreadable != observed.Unreadable || !maps.Equal(roster.Rounds, observed.Rounds) {
					t.Fatalf("a call saw the workers %+v, want %+v", roster, observed)
				}
			}
		})
	}
}

func TestRestorationBeforeReconciliationAndRevokedPermissionBlockExecution(t *testing.T) {
	t.Parallel()
	// Warm restore has capture_page in the ledger.
	ledger := turnload.NewLedger()
	ledger.Restore("s1", turnload.Standing{
		Tools: []turnload.Load{{Tool: "capture_page", Source: turnload.SourceRequested, Need: "see the page"}},
	}, nil)

	executed := false
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register capture_page", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "capture_page", ArgsSchema: map[string]any{"type": "object"}},
		Contract: toolcontract.Contract{Owner: "page"},
		Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) {
			executed = true
			return "ok", nil
		},
	}))

	// 1. Before fresh reconciliation, restore must not confer active authority.
	allowingLoop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools:       reg,
			Policy:      registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}, {Name: "capture_page"}}},
			LoadedTools: ledger.Active,
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/repo", Posture: api.SessionPostureBuild}
	preReconcileTurn, err := allowingLoop.Context.coordinatorToolsForTurn(t.Context(), sess, prompts.CoordinatorProfileID, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
	testutil.FailErr(t, "pre-reconcile turn", err)
	if containsMeta(preReconcileTurn.Metas, "capture_page") || preReconcileTurn.Plan.Immediate("capture_page") {
		t.Fatalf("unreconciled restore conferred immediate authority: metas=%v immediate=%v", namesOf(preReconcileTurn.Metas), preReconcileTurn.Plan.ImmediateNames())
	}

	// 2. After fresh reconciliation revokes capture_page, schema and execution are refused.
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
	if containsMeta(turn.Metas, "capture_page") || turn.Plan.Addressable("capture_page") {
		t.Fatalf("revoked capture_page survived into final plan: metas=%v addressable=%v", namesOf(turn.Metas), turn.Plan.AddressableNames())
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
		api.ToolCall{ID: "call-revoked", Name: "capture_page", Args: map[string]any{}},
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
	plan := toolsurface.Compile([]string{"command", "request_tools"}, []string{"capture_page", "web_search"})
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
		Turn: tools.InvocationTurn{
			TurnSurfaceID:        "implement_investigate",
			TurnOfferedToolNames: []string{"command", "request_tools"},
			TurnToolPlan:         plan,
		},
	}

	// Legal deferred call outside live roster -> tool_loadable == true.
	deferredRefusal := loop.Tools.rejectToolOccurrence(t.Context(), sess, api.ToolCall{Name: "capture_page"}, tctx, policycode.ToolNotOffered, nil)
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
