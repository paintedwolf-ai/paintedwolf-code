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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolscope"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// loadedToolsReader is one kind of chat that can request tools.
type loadedToolsReader struct {
	worker, ask, folderless bool
}

func (r loadedToolsReader) String() string {
	return fmt.Sprintf("worker=%t,ask=%t,folderless=%t", r.worker, r.ask, r.folderless)
}

// caseLedger lets one registered loader serve the ledger of the current case.
type caseLedger struct{ *turnload.Ledger }

// A turn opens on one step and can go on with another. What request_tools
// reports as loaded is on the next request of the step that asked for it,
// whichever step opened the turn, and again when that step returns. What the
// next request cannot offer is refused with its reason. It holds for a chat and
// a worker, in Ask mode and without a folder.
func TestToolsReportedAsLoadedAreOnTheNextRequest(t *testing.T) {
	plans, err := surface.CompileToolPlans(1)
	testutil.FailErr(t, "compile the steps", err)
	folderless, err := surface.CompileToolPlans(0)
	testutil.FailErr(t, "compile the steps without a folder", err)
	identities := map[string]string{"mcp_alpha": "mcp:alpha", "mcp_beta": "mcp:beta"}
	deferred, floor := map[string]bool{}, map[string]bool{}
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
	ledger := &caseLedger{}
	testutil.FailErr(t, "register the loader", tools.RegisterRequestTools(reg, tools.RequestToolsDeps{Activation: ledger, Boundary: recoveryCatalogBoundary{}}))
	metas := []tools.ToolMeta{{Name: "request_tools", ArgsSchema: map[string]any{"type": "object"}}}
	register := func(meta tools.ToolMeta) {
		meta.ArgsSchema = map[string]any{"type": "object"}
		metas = append(metas, meta)
		testutil.FailErr(t, "register "+meta.Name, reg.RegisterDefinition(tools.Definition{
			Meta: meta, Contract: testStandingContract(meta.Name),
			Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
		}))
	}
	for name := range deferred {
		register(tools.ToolMeta{Name: name, Deferred: true})
	}
	register(tools.ToolMeta{Name: "mcp_alpha", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "alpha"})
	register(tools.ToolMeta{Name: "mcp_beta", Deferred: true, Source: tools.ToolSourceMCP, SourceID: "beta", ReadOnlyHint: true})
	for name := range floor {
		if !deferred[name] && name != "request_tools" {
			register(tools.ToolMeta{Name: name})
		}
	}

	for _, reader := range []loadedToolsReader{
		{}, {ask: true}, {folderless: true}, {ask: true, folderless: true},
		{worker: true}, {worker: true, ask: true}, {worker: true, folderless: true}, {worker: true, ask: true, folderless: true},
	} {
		t.Run(reader.String(), func(t *testing.T) {
			readerPlans, current, permitted := plans, steps, metas
			if reader.folderless {
				readerPlans = folderless
			}
			if reader.worker {
				// A worker has its profile, which leaves one tool out, and no steps.
				current = []string{""}
				permitted = slices.DeleteFunc(slices.Clone(metas), func(meta tools.ToolMeta) bool { return meta.Name == "mcp_beta" })
			}
			loaded, refused := 0, 0
			for _, opened := range steps {
				for _, step := range current {
					for _, restored := range []bool{false, true} {
						c := loadedToolsCase{reader: reader, reg: reg, registered: metas, permitted: permitted, step: step}
						ledger.Ledger = turnload.NewLedger()
						c.open(ledger.Ledger, readerPlans[opened], identities, restored)
						where := fmt.Sprintf("opened on %s, now on %q, restored=%t", opened, step, restored)
						loaded += c.checkLoads(t, ledger.Ledger, where, opened)
						if (opened == step || reader.worker) && !restored {
							refused += c.checkRefusals(t, ledger.Ledger, where)
						}
					}
				}
			}
			if loaded == 0 || refused == 0 {
				t.Fatalf("%d tools loaded and %d refused, want some of both", loaded, refused)
			}
		})
	}
}

type loadedToolsCase struct {
	reader                loadedToolsReader
	reg                   *tools.DefaultRegistry
	registered, permitted []tools.ToolMeta
	step                  string
}

// open gives the ledger the surface of a turn that opens on plan.
func (c loadedToolsCase) open(ledger *turnload.Ledger, plan toolsurface.Plan, identities map[string]string, restored bool) {
	opening := turnload.Surface{Immediate: plan.ImmediateNames(), Loadable: plan.DeferredNames(), Identities: identities}
	for name := range identities {
		opening.Authorized = append(opening.Authorized, name)
		if plan.Immediate("request_tools") {
			opening.Loadable = append(opening.Loadable, name)
		}
	}
	opening.Authorized = slices.Concat(opening.Authorized, plan.AddressableNames())
	if restored {
		ledger.Restore("s", turnload.Standing{}, nil)
		ledger.ReconcileCatalog("s", "u1", opening, "")
		return
	}
	ledger.BeginTurn("s", turnload.TurnOpening{
		OpeningMessageID: "u1", Immediate: opening.Immediate, Loadable: opening.Loadable, Authorized: opening.Authorized, Identities: identities,
	}, turnload.Decision{})
}

func (c loadedToolsCase) request(t *testing.T, ledger *turnload.Ledger, step string) coordinatorTurnRequest {
	t.Helper()
	roots := 1
	sess := &api.Session{ID: "s", WorkspacePath: "/repo", Mode: api.SessionModeAgent}
	if c.reader.folderless {
		roots, sess.WorkspacePath = 0, ""
	}
	if c.reader.ask {
		sess.Mode = api.SessionModeAsk
	}
	st := &promptLoopTurnState{coordinatorFrameReady: true}
	if c.reader.worker {
		sess.ParentSessionID = "parent"
	} else {
		st.coordinatorFrame.RunContext = api.CoordinatorRunContext{RunID: "run", WorkflowID: "steps", CurrentPhase: "step", RunStatus: string(api.WorkflowRunStatusRunning), PhaseCoordinatorSurface: step}
	}
	loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{
		Tools: c.reg, Policy: &mutablePolicyStub{metas: c.permitted}, LoadedTools: ledger.Active,
		ProjectRootCount: func(context.Context, *api.Session) (int, error) { return roots, nil },
		BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
			return history, nil
		},
		ContextSurfaceDeps: ContextSurfaceDeps{ReconcileStandingTools: reconcileWithLedger(ledger, nil)},
	}})
	req, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, nil, c.profile(), 0, 12, false, st)
	testutil.FailErr(t, "build a request on "+step, err)
	if !c.reader.worker && !c.reader.ask && req.SurfaceID != step {
		t.Fatalf("the request is on %q, want %q", req.SurfaceID, step)
	}
	return req
}

func (c loadedToolsCase) profile() string {
	if c.reader.worker {
		return "implementer"
	}
	return prompts.CoordinatorProfileID
}

func (c loadedToolsCase) ask(t *testing.T, asking coordinatorTurnRequest, name string) (result turnload.RequestToolsResult, err error) {
	t.Helper()
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s", Agent: c.profile()},
		Turn:     tools.InvocationTurn{TurnSurfaceID: asking.SurfaceID, TurnToolPlan: asking.ToolPlan},
	}
	if !c.reader.folderless {
		tctx.Source.Roots = []projectroot.RootRef{{ID: "root", Path: "/repo"}}
	}
	tctx.Source.AskMode = c.reader.ask
	raw, err := c.reg.Run(t.Context(), "request_tools", map[string]any{"need": name}, tctx)
	if err == nil {
		testutil.FailErr(t, "read the answer", json.Unmarshal([]byte(raw), &result))
	}
	return result, err
}

func (c loadedToolsCase) checkLoads(t *testing.T, ledger *turnload.Ledger, where, opened string) int {
	t.Helper()
	asking := c.request(t, ledger, c.step)
	if !asking.ToolPlan.Immediate("request_tools") {
		return 0
	}
	var loaded []string
	for _, name := range asking.ToolPlan.DeferredNames() {
		result, err := c.ask(t, asking, name)
		testutil.FailErr(t, where+": request "+name, err)
		answered := slices.Concat(result.Loaded, result.AlreadyLoaded)
		if !slices.Contains(answered, name) || len(result.NotLoaded) != 0 {
			t.Fatalf("%s: %s can be requested and was not loaded: %+v", where, name, result)
		}
		loaded = append(loaded, answered...)
	}
	for _, when := range []string{"next", "after the opening step returned"} {
		offered := offeredNames(c.request(t, ledger, c.step).Req.Tools)
		for _, name := range loaded {
			if !slices.Contains(offered, name) {
				t.Fatalf("%s, %s: %s was reported as loaded and is not offered: %v", where, when, name, offered)
			}
		}
		c.request(t, ledger, opened)
	}
	return len(loaded)
}

func (c loadedToolsCase) checkRefusals(t *testing.T, ledger *turnload.Ledger, where string) (refused int) {
	t.Helper()
	asking := c.request(t, ledger, c.step)
	if !asking.ToolPlan.Immediate("request_tools") {
		return 0
	}
	for _, meta := range c.registered {
		if asking.ToolPlan.Addressable(meta.Name) {
			continue
		}
		want, listed := policycode.ToolRequestUnmatched, policycode.ToolNotOffered
		switch {
		case c.reader.ask && !tools.AllowedInAsk(meta):
			want, listed = policycode.SessionAskModeActive, policycode.SessionAskModeActive
		case !c.reader.worker && c.reader.folderless && toolscope.RequiresProjectRoots(meta.Name):
			want, listed = policycode.ProjectHasNoRoots, policycode.ProjectHasNoRoots
		}
		result, err := c.ask(t, asking, meta.Name)
		if err != nil {
			if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != want {
				t.Fatalf("%s: %s refused with %v, want %s", where, meta.Name, err, want)
			}
		} else if slices.Contains(slices.Concat(result.Loaded, result.AlreadyLoaded), meta.Name) ||
			!slices.Contains(result.NotLoaded, turnload.ToolNotLoaded{Tool: meta.Name, Code: listed.String()}) {
			t.Fatalf("%s: %s cannot be offered, want it listed with %s: %+v", where, meta.Name, listed, result)
		}
		refused++
	}
	return refused
}
