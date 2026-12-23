package promptloop

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func (l *promptContext) compileRuntimeToolPlan(
	plan toolsurface.Plan,
	runCtx api.CoordinatorRunContext,
	metas []tools.ToolMeta,
	activated map[string]bool,
	mcpPlan tools.MCPToolPlan,
	openWorld bool,
	sess *api.Session,
) toolsurface.Plan {
	return l.compileRuntimeToolPlanForSurface(context.Background(), newOfferSelection(), plan, toolcontract.SurfaceImplementInvestigate, runCtx, metas, activated, mcpPlan, openWorld, sess)
}

func TestCompiledSurfaceOffersCommandOnInvestigateFloor(t *testing.T) {
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: toolcontract.SurfaceImplementInvestigate}, 1)
	testutil.FailErr(t, "compile tool plan", err)
	if plan.Deferred("command") || !slices.Contains(plan.AddressableNames(), "command") {
		t.Fatalf("investigate must offer command on its floor: %v", plan.AddressableNames())
	}
	for _, retired := range []string{"read", "grep", "find", "list_dir", "jq"} {
		if plan.Addressable(retired) {
			t.Fatalf("retired routine schema %s must not be offered on surface: %v", retired, plan.AddressableNames())
		}
	}
	// Job controls follow a live command job, not the command schema.
	for _, control := range []string{"command_output", "command_stop"} {
		if slices.Contains(plan.AddressableNames(), control) && !plan.Deferred(control) {
			t.Fatalf("%s offered without a live job: %v", control, plan.AddressableNames())
		}
	}
}

func TestCompiledSurfaceLiveResourceAddsWaitOnInvestigate(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
				return toolcontract.ResourcePresence{CommandJobs: true}
			},
		},
	})
	sess := &api.Session{ID: "s1", WorkspacePath: "/tmp/repo"}
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: toolcontract.SurfaceImplementInvestigate}, 1)
	testutil.FailErr(t, "compile tool plan", err)
	plan = loop.Context.compileRuntimeToolPlanForSurface(t.Context(), newOfferSelection(), plan, toolcontract.SurfaceImplementInvestigate, api.CoordinatorRunContext{}, nil, nil, tools.MCPToolPlan{}, false, sess)
	for _, name := range []string{"command_output", "command_stop", "wait"} {
		if !plan.Immediate(name) {
			t.Fatalf("investigate + live jobs missing immediate %s: %v", name, plan.ImmediateNames())
		}
	}
}

func TestCompiledTurnPlanAdmitsActivatedOpenWorld(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			LoadedTools: func(string) map[string]bool {
				return map[string]bool{"mcp_github_create_pr": true}
			},
		},
	})
	sess := &api.Session{ID: "s1", WorkspacePath: "/tmp/repo"}
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_park"}, 1)
	testutil.FailErr(t, "compile tool plan", err)
	active := loop.Context.activeDeferredTools(sess)
	permitted := []tools.ToolMeta{{Name: "mcp_github_create_pr", SourceID: "github"}}
	plan = loop.Context.compileRuntimeToolPlanForSurface(t.Context(), newOfferSelection(), plan, "implement_park", api.CoordinatorRunContext{}, permitted, active, tools.MCPToolPlan{}, false, sess)
	if !plan.Immediate("mcp_github_create_pr") {
		t.Fatalf("activated MCP must bypass surface: %v", plan.ImmediateNames())
	}
	for _, name := range []string{"command_output", "command_stop"} {
		if plan.Addressable(name) {
			t.Fatalf("park floor without live jobs must not offer %s: %v", name, plan.AddressableNames())
		}
	}
	if plan.Addressable("request_tools") {
		t.Fatalf("activated MCP must not open tool requests on park: %v", plan.AddressableNames())
	}

	closed, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "workflow_compose"}, 1)
	testutil.FailErr(t, "compile workflow compose plan", err)
	closed = loop.Context.compileRuntimeToolPlanForSurface(t.Context(), newOfferSelection(), closed, "workflow_compose", api.CoordinatorRunContext{}, permitted, active, tools.MCPToolPlan{}, false, sess)
	if !closed.Immediate("mcp_github_create_pr") {
		t.Fatalf("activated MCP must bypass workflow compose: %v", closed.ImmediateNames())
	}
	for _, name := range []string{"command_output", "command_stop"} {
		if closed.Addressable(name) {
			t.Fatalf("workflow compose without jobs admits %s: %v", name, closed.AddressableNames())
		}
	}
}

func TestAllCommandSurfacesPromoteJobControlsWithLiveResources(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	sess := &api.Session{ID: "s-res", WorkspacePath: "/tmp/repo"}
	emptyLoop := NewPromptLoop(PromptLoopDeps{})
	liveLoop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
				return toolcontract.ResourcePresence{CommandJobs: true}
			},
		},
	})
	for _, id := range catalog.SurfaceIDs() {
		row, rowErr := catalog.Surface(id)
		testutil.FailErr(t, "load surface "+id, rowErr)
		if !slices.Contains(row.FloorTools(), "command") && !slices.Contains(row.LoadableTools(), "command") {
			continue
		}
		basePlan, compileErr := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: id}, 1)
		testutil.FailErr(t, "compile surface "+id, compileErr)
		emptyPlan := emptyLoop.Context.compileRuntimeToolPlanForSurface(t.Context(), newOfferSelection(), basePlan, id, api.CoordinatorRunContext{}, nil, nil, tools.MCPToolPlan{}, false, sess)
		for _, name := range []string{"command_output", "command_stop"} {
			if emptyPlan.Addressable(name) {
				t.Errorf("surface %s offered %s without live/retained job: %v", id, name, emptyPlan.AddressableNames())
			}
		}
		livePlan := liveLoop.Context.compileRuntimeToolPlanForSurface(t.Context(), newOfferSelection(), basePlan, id, api.CoordinatorRunContext{}, nil, nil, tools.MCPToolPlan{}, false, sess)
		for _, name := range []string{"command_output", "command_stop"} {
			if !livePlan.Immediate(name) {
				t.Errorf("surface %s failed to promote %s with live/retained job: %v", id, name, livePlan.ImmediateNames())
			}
		}
	}
}

func TestCompiledRootlessSurfaceRejectsRuntimeOpenWorldTools(t *testing.T) {
	plan := toolsurface.Compile([]string{"request_tools", "mcp_coropa_intel_search"}, []string{"write"})
	plan = filterToolPlanForRootCount(plan, 0)
	for _, name := range []string{"request_tools", "mcp_coropa_intel_search", "write"} {
		if plan.Addressable(name) {
			t.Fatalf("root-bound %s survived the rootless plan: %v", name, plan.AddressableNames())
		}
	}
}

func TestCoordinatorToolsForTurnDefersSmallAutomaticMCPSet(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register mcp", reg.RegisterDefinition(tools.Definition{
		Meta: tools.ToolMeta{
			Name: "mcp_coropa_intel_search", Deferred: true, Description: "Federated search",
			Source: tools.ToolSourceMCP, SourceID: "coropa", ArgsSchema: map[string]any{"type": "object"},
		},
		Contract: toolcontract.External("mcp:coropa"),
		Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "read"},
				{Name: "request_tools"},
				{Name: "mcp_coropa_intel_search", Deferred: true, Description: "Federated search", Source: tools.ToolSourceMCP, SourceID: "coropa"},
			}},
			Tools: reg,
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	got, plan := mustCoordinatorToolsForTurn(t, loop, sess, inject.CoordinatorTurnFrame{})
	if containsMeta(got, "mcp_coropa_intel_search") {
		t.Fatalf("automatic MCP must remain deferred by default: %v", namesOf(got))
	}
	if !plan.Deferred("mcp_coropa_intel_search") {
		t.Fatalf("automatic MCP must be requestable via request_tools: %v", plan.DeferredNames())
	}
}

// Live jobs expose their control tools.
func TestCoordinatorToolsForTurnPutsLiveJobControlsOnTheWire(t *testing.T) {
	metas := []tools.ToolMeta{
		{Name: "read"},
		{Name: "request_tools"},
		{Name: "command", Deferred: true},
		{Name: "command_output", Deferred: true},
		{Name: "command_stop", Deferred: true},
		{Name: "wait", Deferred: true},
	}
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}

	idle := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: metas},
		},
	})
	got, _ := mustCoordinatorToolsForTurn(t, idle, sess, inject.CoordinatorTurnFrame{})
	if containsMeta(got, "command_output") {
		t.Fatalf("no live job should mean no control schema: %v", namesOf(got))
	}

	live := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: metas},
			LiveResources: func(context.Context, string) toolcontract.ResourcePresence {
				return toolcontract.ResourcePresence{CommandJobs: true}
			},
		},
	})
	got, _ = mustCoordinatorToolsForTurn(t, live, sess, inject.CoordinatorTurnFrame{})
	for _, name := range []string{"command_output", "command_stop", "wait"} {
		if !containsMeta(got, name) {
			t.Fatalf("a live job must put %s on the wire: %v", name, namesOf(got))
		}
	}
}

func TestCoordinatorToolsForTurnOffersSurfaceStickyProfileDeferredTool(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "scan_list", Deferred: true},
				{Name: "request_tools"},
			}},
		},
	})
	sess := &api.Session{
		ID: "s1", AgentType: prompts.CoordinatorProfileID,
		WorkspacePath: "/tmp/repo", Posture: api.SessionPostureVet,
	}
	frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{
		WorkflowID: "security-survey", RunStatus: "running",
		PhaseCoordinatorSurface: "orchestrate_plan",
	}}
	got, plan := mustCoordinatorToolsForTurn(t, loop, sess, frame)
	if !containsMeta(got, "scan_list") {
		t.Fatalf("surface-sticky scan_list missing from provider tools: %v", namesOf(got))
	}
	if !plan.Immediate("scan_list") {
		t.Fatalf("scan_list plan mode = %v", plan.Availability("scan_list"))
	}
}

func TestEveryCoordinatorSurfaceProjectsItsCompiledImmediateSet(t *testing.T) {
	catalog, err := surfacecatalog.Load()
	testutil.FailErr(t, "load coordinator surfaces", err)
	for _, surfaceID := range catalog.SurfaceIDs() {
		t.Run(surfaceID, func(t *testing.T) {
			plan, planErr := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surfaceID}, 1)
			testutil.FailErr(t, "compile tool plan", planErr)
			metas := make([]tools.ToolMeta, 0, len(plan.AddressableNames()))
			for _, name := range plan.AddressableNames() {
				metas = append(metas, tools.ToolMeta{Name: name, Deferred: true})
			}
			offered := trimCoordinatorToolMetasForPlan(newOfferSelection(), plan, surfaceID, metas, nil, nil, nil)
			for _, name := range plan.ImmediateNames() {
				if !containsMeta(offered, name) {
					t.Fatalf("immediate tool %q omitted when profile metadata marks it deferred", name)
				}
			}
			for _, name := range plan.DeferredNames() {
				if containsMeta(offered, name) {
					t.Fatalf("deferred tool %q was offered before activation", name)
				}
			}
			if plan.Addressable("task") {
				assertSpawnWithdrawal(t, plan, metas)
			}
		})
	}
}

func assertSpawnWithdrawal(t *testing.T, floor toolsurface.Plan, metas []tools.ToolMeta) {
	t.Helper()
	project := func(allowed []string) *modelcall.PromptProvenance {
		selection := newOfferSelection()
		plan := selection.promote(floor, modelcall.ToolActivation, "task")
		selection.withhold(plan, metas)
		plan = filterToolPlanForPermitted(plan, metas, allowed, selection.decisions)
		offered := trimCoordinatorToolMetasForPlan(selection, plan, "", metas, nil, allowed, nil)
		if containsMeta(offered, "task") != (len(allowed) > 0) || plan.Addressable("task") != (len(allowed) > 0) {
			t.Fatalf("spawn availability and projection disagree with roster %v", allowed)
		}
		prov := modelcall.BuildPromptProvenance(nil, offered, "session", "agent", "same")
		prov.ToolSelection = selection.decisions
		return prov
	}
	open, closed := project([]string{"observer"}), project([]string{})
	before := make(map[string]modelcall.PromptSourceEntry)
	for _, src := range open.Sources {
		before[src.SourceID] = src
	}
	changes := closed.ToolSelection.TransitionReceipts(open.ToolSelection, before, closed.Sources)
	if !slices.ContainsFunc(changes, func(r modelcall.PromptChangeReceipt) bool {
		return r.CoversRemoval(before["tool:task"], "same") && r.Reason == string(modelcall.ToolSpawnScope)
	}) {
		t.Fatalf("missing spawn withdrawal: %v", changes)
	}
}

func TestCommandSurfaceEffectsTransitionUsesUnprojectedInput(t *testing.T) {
	unprojected := tools.ToolMeta{
		Name:        "command",
		Description: "Run a command.",
		ArgsSchema:  map[string]any{"type": "object", "properties": map[string]any{"command": map[string]any{"type": "string"}}},
	}
	rawLookup := func(name string) (tools.ToolMeta, bool) {
		if name == "command" {
			return unprojected, true
		}
		return tools.ToolMeta{}, false
	}
	project := func(surfaceID, projectedDesc string) *modelcall.PromptProvenance {
		t.Helper()
		plan := toolsurface.Compile([]string{"command", "update_progress"}, nil)
		selection := newOfferSelection()
		all := []tools.ToolMeta{
			{Name: "command", Description: projectedDesc, ArgsSchema: unprojected.ArgsSchema},
			{Name: "update_progress", Description: "Update progress.", ArgsSchema: map[string]any{"type": "object"}},
		}
		offered := trimCoordinatorToolMetasForPlan(selection, plan, surfaceID, all, rawLookup, nil, nil)
		prov := modelcall.BuildPromptProvenance(nil, offered, "session", "coordinator", "same")
		prov.ToolSelection = selection.decisions
		return prov
	}
	investigate := project("implement_investigate", "Run a command. Mutation and external.")
	park := project("implement_park", "Run a command.")
	before := map[string]modelcall.PromptSourceEntry{}
	for _, src := range investigate.Sources {
		before[src.SourceID] = src
	}
	changes := park.ToolSelection.TransitionReceipts(investigate.ToolSelection, before, park.Sources)
	if !slices.ContainsFunc(changes, func(r modelcall.PromptChangeReceipt) bool {
		return r.SourceID == "tool:command" && r.Reason == string(modelcall.ToolCommandEffects)
	}) {
		t.Fatalf("command surface transition receipts = %+v, want %s receipt for tool:command", changes, modelcall.ToolCommandEffects)
	}
	// A failed declared-surface lookup must not silently fall back to progress authority.
	undeclared := project("undeclared_surface", "Run a command.")
	if got := undeclared.ToolSelection["tool:command"].Schema; got != "" {
		t.Fatalf("failed declared-surface lookup fell back to schema authority %q, want empty", got)
	}
}

func TestCompiledTurnPlanIncludesMCPOnInvestigate(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register mcp", reg.RegisterDefinition(tools.Definition{
		Meta:     tools.ToolMeta{Name: "mcp_coropa_intel_search", Source: tools.ToolSourceMCP, SourceID: "coropa", ArgsSchema: map[string]any{"type": "object"}},
		Contract: toolcontract.External("mcp:coropa"),
		Handler:  func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
		},
	})
	sess := &api.Session{ID: "s1", WorkspacePath: "/tmp/repo"}
	plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_investigate"}, 1)
	testutil.FailErr(t, "compile investigate plan", err)
	metas := reg.List()
	mcpPlan := tools.PlanMCPTools(metas, nil)
	plan = loop.Context.compileRuntimeToolPlan(plan, api.CoordinatorRunContext{}, metas, nil, mcpPlan, true, sess)
	if !plan.Addressable("mcp_coropa_intel_search") {
		t.Fatalf("investigate must allow MCP invoke without request_tools: %v", plan.AddressableNames())
	}
	park, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: "implement_park"}, 1)
	testutil.FailErr(t, "compile park plan", err)
	park = loop.Context.compileRuntimeToolPlan(park, api.CoordinatorRunContext{}, metas, nil, mcpPlan, false, sess)
	if park.Addressable("mcp_coropa_intel_search") {
		t.Fatalf("park must not allow MCP: %v", park.AddressableNames())
	}
}

func TestCoordinatorMCPAuthorityAcrossLoadingModes(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	const name = "mcp_catalog_lookup"
	meta := tools.ToolMeta{Name: name, Source: tools.ToolSourceMCP, SourceID: "catalog", AlwaysLoad: true, ArgsSchema: map[string]any{"type": "object"}}
	testutil.FailErr(t, "register", reg.RegisterDefinition(tools.Definition{
		Meta: meta, Contract: toolcontract.External("mcp:catalog"),
		Handler: func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "", nil },
	}))
	for _, tc := range []struct {
		label                     string
		authorized, active, eager bool
	}{
		{"missing", false, false, false},
		{"withdrawn", false, true, false},
		{"eager", true, false, true},
		{"activated", true, true, false},
		{"deferred", true, false, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			permitted := []tools.ToolMeta{{Name: "read"}, {Name: "request_tools"}}
			if tc.authorized {
				permitted = append(permitted, reg.List()...)
			}
			loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{
				Policy: registryTestPolicy{metas: permitted}, Tools: reg,
				LoadedTools: func(string) map[string]bool {
					if tc.active {
						return map[string]bool{name: true}
					}
					return nil
				},
				ContextSurfaceDeps: ContextSurfaceDeps{MCPAlwaysLoad: func(context.Context, *api.Session) map[string]bool { return map[string]bool{meta.SourceID: tc.eager} }},
			}})
			sess := &api.Session{ID: "session", AgentType: prompts.CoordinatorProfileID, WorkspacePath: t.TempDir(), Posture: api.SessionPostureBuild}
			got, plan := mustCoordinatorToolsForTurn(t, loop, sess, inject.CoordinatorTurnFrame{})
			want := tc.authorized && (tc.active || tc.eager)
			if containsMeta(got, name) != want || plan.Immediate(name) != want || plan.Addressable(name) != tc.authorized {
				t.Fatalf("wire=%v immediate=%v deferred=%v", namesOf(got), plan.ImmediateNames(), plan.DeferredNames())
			}
		})
	}
}

func TestAskMCPRequiresEnabledProvider(t *testing.T) {
	meta := tools.ToolMeta{Name: "mcp_catalog_lookup", Source: tools.ToolSourceMCP, SourceID: "catalog", ReadOnlyHint: true, AlwaysLoad: true}
	sess := &api.Session{ID: "session", Mode: api.SessionModeAsk, AgentType: prompts.CoordinatorProfileID, WorkspacePath: t.TempDir()}
	deps := ContextDeps{Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "request_tools"}, meta}}, LoadedTools: func(string) map[string]bool { return map[string]bool{meta.Name: true} }}
	for _, modes := range []map[string]bool{nil, {}, {meta.SourceID: false}, {meta.SourceID: true}} {
		if modes != nil {
			deps.MCPAlwaysLoad = func(context.Context, *api.Session) map[string]bool { return modes }
		}
		loop := NewPromptLoopForTest(PromptLoopDeps{Context: deps})
		got, plan := mustCoordinatorToolsForTurn(t, loop, sess, inject.CoordinatorTurnFrame{})
		if _, enabled := modes[meta.SourceID]; containsMeta(got, meta.Name) != enabled || plan.Addressable(meta.Name) != enabled {
			t.Fatalf("modes=%v offered=%v addressable=%v", modes, namesOf(got), plan.AddressableNames())
		}
	}
}

func TestCoordinatorToolsForTurnDefersAutomaticMCPSet(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "request_tools"},
				{Name: "mcp_alpha_read", Source: tools.ToolSourceMCP, SourceID: "alpha"},
				{Name: "mcp_beta_read", Source: tools.ToolSourceMCP, SourceID: "beta"},
			}},
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	got, plan := mustCoordinatorToolsForTurn(t, loop, sess, inject.CoordinatorTurnFrame{})
	if containsMeta(got, "mcp_alpha_read") || containsMeta(got, "mcp_beta_read") {
		t.Fatalf("automatic MCP set must remain deferred: %v", namesOf(got))
	}
	if !plan.Deferred("mcp_alpha_read") || !plan.Deferred("mcp_beta_read") {
		t.Fatalf("automatic MCP schemas must remain requestable: %v", plan.DeferredNames())
	}
}

func TestCoordinatorToolsForTurnIntersectsActiveSurface(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "read"},
				{Name: "command"},
				{Name: "task"},
				{Name: "wait"},
			}},
			ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
				return surface.ImplementSessionState{WorkersInFlight: 1}
			},
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	got, _ := mustCoordinatorToolsForTurn(t, loop, sess, inject.CoordinatorTurnFrame{})
	if containsMeta(got, "read") {
		t.Fatalf("park wire must not leak off-surface profile tools: %v", namesOf(got))
	}
	if !containsMeta(got, "wait") || !containsMeta(got, "task") || !containsMeta(got, "command") {
		t.Fatalf("park wire missing coordination or read-only command tools: %v", namesOf(got))
	}
}

func TestCoordinatorToolsForTurnHidesMCPOnPark(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "read"},
				{Name: "mcp_coropa_intel_search", Source: tools.ToolSourceMCP, SourceID: "coropa"},
			}},
			ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
				return surface.ImplementSessionState{WorkersInFlight: 1}
			},
		},
	})
	sess := &api.Session{ID: "s1", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	got, _ := mustCoordinatorToolsForTurn(t, loop, sess, inject.CoordinatorTurnFrame{})
	if containsMeta(got, "mcp_coropa_intel_search") {
		t.Fatalf("park must not offer unactivated MCP: %v", namesOf(got))
	}
}

func namesOf(metas []tools.ToolMeta) []string {
	out := make([]string, 0, len(metas))
	for _, meta := range metas {
		out = append(out, meta.Name)
	}
	return out
}

func containsMeta(metas []tools.ToolMeta, name string) bool {
	for _, meta := range metas {
		if meta.Name == name {
			return true
		}
	}
	return false
}

func TestCompiledTurnPlanUnknownSurfaceDenies(t *testing.T) {
	if surfaceAllowsTool(toolsurface.Compile(nil, nil), "not_a_surface", "command") {
		t.Fatal("unknown surface must deny")
	}
	if !surfaceAllowsTool(toolsurface.Plan{}, "", "command") {
		t.Fatal("no coordinator surface must leave worker invocation unconstrained")
	}
}

func mustCoordinatorToolsForTurn(
	t *testing.T,
	loop *PromptLoop,
	sess *api.Session,
	frame inject.CoordinatorTurnFrame,
) ([]tools.ToolMeta, toolsurface.Plan) {
	t.Helper()
	turn, err := loop.Context.coordinatorToolsForTurn(
		context.Background(), sess, prompts.CoordinatorProfileID, nil, 0, 8, frame, nil,
	)
	testutil.FailErr(t, "compile coordinator tools", err)
	return turn.Metas, turn.Plan
}

func TestWorkerGrantReceiptsBindOnlyTheDeclaredProjection(t *testing.T) {
	raw := tools.ToolMeta{
		Name:               toolcontract.ToolPython,
		Description:        "base",
		DescriptionEffects: map[string]string{string(modelcall.ToolPythonSecrets): "conditional"},
		ArgsSchema:         map[string]any{"type": "object"},
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register Python", reg.RegisterDerived(raw, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "", nil
	}))
	project := func(meta tools.ToolMeta) *modelcall.PromptProvenance {
		t.Helper()
		loop := NewPromptLoopForTest(PromptLoopDeps{Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{meta}}, Tools: reg,
		}})
		sess := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: "implementer"}
		turn, err := loop.Context.coordinatorToolsForTurn(t.Context(), sess, sess.AgentType, nil, 0, 8, inject.CoordinatorTurnFrame{}, nil)
		testutil.FailErr(t, "compile worker tools", err)
		prov := modelcall.BuildPromptProvenance(nil, turn.Metas, sess.ID, sess.AgentType, "same")
		prov.ToolSelection = turn.selection
		return prov
	}
	receipts := func(from, to *modelcall.PromptProvenance) []modelcall.PromptChangeReceipt {
		before := make(map[string]modelcall.PromptSourceEntry)
		for _, src := range from.Sources {
			before[src.SourceID] = src
		}
		return to.ToolSelection.TransitionReceipts(from.ToolSelection, before, to.Sources)
	}
	for _, grant := range []bool{false, true} {
		from := project(tools.ProjectPythonDescription(raw, grant))
		next := tools.ProjectPythonDescription(raw, !grant)
		if got := receipts(from, project(next)); len(got) != 1 || got[0].Reason != string(modelcall.ToolPythonSecrets) {
			t.Fatalf("transition from grant=%t produced %+v", grant, got)
		}
		next.ArgsSchema = map[string]any{"type": "object", "required": []any{"other"}}
		if got := receipts(from, project(next)); len(got) != 0 {
			t.Fatalf("grant change authorized unrelated schema drift: %+v", got)
		}
	}
}
