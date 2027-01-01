package promptloop

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// A turn opens on one step and can go on with another. What request_tools
// reports as loaded is on the next request of the step that asked for it,
// whichever step opened the turn, and again when that step returns.
func TestToolsReportedAsLoadedAreOnTheNextRequest(t *testing.T) {
	const connected = "mcp_alpha"
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "compile the steps", err)
	deferred := map[string]bool{connected: true}
	floor := map[string]bool{}
	steps := make([]string, 0, len(plans))
	for id, plan := range plans {
		steps = append(steps, id)
		for _, name := range plan.DeferredNames() {
			deferred[name] = true
		}
		for _, name := range plan.ImmediateNames() {
			floor[name] = true
		}
	}
	slices.Sort(steps)
	reg := tools.NewDefaultRegistry()
	var metas []tools.ToolMeta
	register := func(meta tools.ToolMeta) {
		meta.ArgsSchema = map[string]any{"type": "object"}
		metas = append(metas, meta)
		if meta.Name == "request_tools" {
			return // Each case registers the loader for its own ledger.
		}
		testutil.FailErr(t, "register "+meta.Name, reg.RegisterDefinition(tools.Definition{
			Meta: meta, Contract: testStandingContract(meta.Name),
			Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
		}))
	}
	for name := range deferred {
		if name != connected {
			register(tools.ToolMeta{Name: name, Deferred: true})
		}
	}
	register(tools.ToolMeta{Name: connected, Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha"})
	for name := range floor {
		if !deferred[name] {
			register(tools.ToolMeta{Name: name})
		}
	}

	asked := 0
	for _, opened := range steps {
		for _, current := range steps {
			for _, restored := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/restored=%t", opened, current, restored), func(t *testing.T) {
					ledger := turnload.NewLedger()
					loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{
						Tools: reg, Policy: &mutablePolicyStub{metas: metas}, LoadedTools: ledger.Active,
						ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
						BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
							return history, nil
						},
						ContextSurfaceDeps: ContextSurfaceDeps{ReconcileStandingTools: reconcileWithLedger(ledger, nil)},
					}})
					sess := &api.Session{ID: "s", WorkspacePath: "/repo", Mode: api.SessionModeAgent}
					request := func(step string) coordinatorTurnRequest {
						t.Helper()
						st := &promptLoopTurnState{coordinatorFrameReady: true, coordinatorFrame: inject.CoordinatorTurnFrame{
							RunContext: api.CoordinatorRunContext{RunID: "run", WorkflowID: "steps", CurrentPhase: "step", RunStatus: string(api.WorkflowRunStatusRunning), PhaseCoordinatorSurface: step},
						}}
						req, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, nil, prompts.CoordinatorProfileID, 0, 12, false, st)
						testutil.FailErr(t, "build a request on "+step, err)
						if req.SurfaceID != step {
							t.Fatalf("the request is on %q, want %q", req.SurfaceID, step)
						}
						return req
					}
					opening := openedSurface(plans[opened], connected)
					if restored {
						ledger.Restore(sess.ID, turnload.Standing{}, nil)
						ledger.ReconcileCatalog(sess.ID, "u1", opening, "")
					} else {
						ledger.BeginTurn(sess.ID, turnload.TurnOpening{
							OpeningMessageID: "u1", Immediate: opening.Immediate, Loadable: opening.Loadable, Authorized: opening.Authorized, Identities: opening.Identities,
						}, turnload.Decision{})
					}

					asking := request(current)
					loader := tools.NewDefaultRegistry()
					for _, meta := range metas {
						if def, ok := reg.Definition(meta.Name); ok {
							testutil.FailErr(t, "register "+meta.Name, loader.RegisterDefinition(def))
						}
					}
					testutil.FailErr(t, "register the loader", tools.RegisterRequestTools(loader, tools.RequestToolsDeps{Activation: ledger, Boundary: recoveryCatalogBoundary{}}))
					var loaded []string
					for _, name := range asking.ToolPlan.DeferredNames() {
						raw, err := loader.Run(t.Context(), "request_tools", map[string]any{"need": name}, tools.ToolContext{
							Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: prompts.CoordinatorProfileID},
							Turn:     tools.InvocationTurn{TurnSurfaceID: current, TurnToolPlan: asking.ToolPlan},
						})
						testutil.FailErr(t, "request "+name, err)
						var result turnload.RequestToolsResult
						testutil.FailErr(t, "read the answer", json.Unmarshal([]byte(raw), &result))
						answered := slices.Concat(result.Loaded, result.AlreadyLoaded)
						if !slices.Contains(answered, name) {
							t.Fatalf("%s can be requested and was not loaded: %+v", name, result)
						}
						loaded = append(loaded, answered...)
					}
					asked += len(loaded)
					for _, when := range []string{"next", "after the opening step returned"} {
						offered := offeredNames(request(current).Req.Tools)
						for _, name := range loaded {
							if !slices.Contains(offered, name) {
								t.Fatalf("%s: %s was reported as loaded and is not offered: %v", when, name, offered)
							}
						}
						request(opened)
					}
				})
			}
		}
	}
	if asked == 0 {
		t.Fatal("no step let a tool be requested")
	}
}

// openedSurface is the surface that a turn opening on plan gives the ledger.
func openedSurface(plan toolsurface.Plan, connected string) turnload.Surface {
	out := turnload.Surface{Immediate: plan.ImmediateNames(), Loadable: plan.DeferredNames(), Identities: map[string]string{connected: "mcp:alpha"}}
	if plan.Immediate("request_tools") {
		out.Loadable = append(out.Loadable, connected)
	}
	out.Authorized = slices.Concat(out.Immediate, out.Loadable, []string{connected})
	return out
}
