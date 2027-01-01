package promptloop

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestToolProceduresCloseStandingPrefixBeforeSourceBrief(t *testing.T) {
	l := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedures: func(context.Context, *api.Session, prompts.Reader) (string, error) { return "tool procedures", nil },
			},
		},
	})
	messages := []api.Message{
		{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding},
		{Role: api.MessageRoleSystem, Content: "source brief"},
		{Role: api.MessageRoleUser, Content: "request", PromptCacheBreakpoint: api.PromptCacheTierHistory},
	}
	out, err := l.Tools.appendToolProcedures(t.Context(), &api.Session{ID: "s"}, testCoordinatorReader(t, "read"), messages)
	testutil.FailErr(t, "append tool procedures", err)
	if len(out) != 4 || out[1].Content != "tool procedures" || out[1].PromptCacheBreakpoint != api.PromptCacheTierStanding || out[0].PromptCacheBreakpoint != api.PromptCacheTierNone || out[2].Content != "source brief" || out[3].PromptCacheBreakpoint != api.PromptCacheTierHistory {
		t.Fatalf("incorrect prefix boundary: %+v", out)
	}
	if messages[0].PromptCacheBreakpoint != api.PromptCacheTierStanding {
		t.Fatal("changed the assembly input")
	}
}

func TestProviderRequestProceduresUseActualToolSet(t *testing.T) {
	active := map[string]bool{}
	var delivered []string
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy:      registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}, {Name: "page_act", Deferred: true}}},
			LoadedTools: func(string) map[string]bool { return active },
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedures: func(_ context.Context, _ *api.Session, reader prompts.Reader) (string, error) {
					offered := reader.Offered()
					delivered = slices.Clone(offered)
					if slices.Contains(offered, "page_act") {
						return "runner procedure", nil
					}
					return "", nil
				},
			},
		},
	})
	sess := &api.Session{ID: "procedures", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	history := []api.Message{{Role: api.MessageRoleSystem, Content: "stable charter", ContextPinned: true}, {Role: api.MessageRoleUser, Content: "inspect the project"}}
	for _, activated := range []bool{false, true, false, true} {
		active = map[string]bool{}
		if activated {
			active["page_act"] = true
		}
		turn, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, &promptLoopTurnState{})
		testutil.FailErr(t, "build provider request", err)
		wireNames := namesOf(turn.Req.Tools)
		if slices.Sort(delivered); !slices.Equal(delivered, slices.Sorted(slices.Values(wireNames))) {
			t.Fatalf("procedures saw %v, provider saw %v", delivered, wireNames)
		}
		count := 0
		for _, msg := range turn.Req.Messages {
			if msg.Content == "runner procedure" {
				count++
				if msg.Authority != api.ContentAuthoritySystem || msg.Origin != api.MessageOriginHost {
					t.Fatal("host tool procedures lost instruction authority")
				}
				if !msg.ContextPinned {
					t.Fatal("procedure is not pinned")
				}
			}
		}
		want := 0
		if activated {
			want = 1
		}
		if count != want {
			t.Fatalf("activated=%v: %d procedure blocks, want %d", activated, count, want)
		}
		if turn.Req.Messages[len(turn.Req.Messages)-1].Content != "inspect the project" {
			t.Fatal("procedure displaced the user tail")
		}
	}
	if len(history) != 2 {
		t.Fatal("request assembly mutated history")
	}
}

// Closeout repairs keep the closed turn's tools callable, so the coordinator
// can resume work; only the final prose turn forbids calls, keeping definitions.
func TestCloseoutRepairToolUseFollowsTurnFinality(t *testing.T) {
	retained := guidance.RetainedCloseout{}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "read"}, {Name: "request_tools"}}},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
		Closeout: CloseoutDeps{
			CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout { return retained },
		},
	})
	sess := &api.Session{ID: "repair", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	history := []api.Message{{Role: api.MessageRoleSystem, Content: "charter", ContextPinned: true}, {Role: api.MessageRoleUser, Content: "report"}}
	document := guidance.RetainedCloseout{Active: true, DocumentAttempt: 1, ForcedBy: []string{policycode.ReportFenceUnreadable.String()}}
	for _, tc := range []struct {
		name      string
		retained  guidance.RetainedCloseout
		final     bool
		wantTools bool
	}{
		{name: "no repair", wantTools: true},
		{name: "citation repair", retained: guidance.RetainedCloseout{Active: true, Attempt: 1, ForcedBy: []string{policycode.InvestHandleNotObserved.String()}}, wantTools: true},
		{name: "document repair", retained: document, wantTools: true},
		{name: "document repair on the final turn", retained: document, final: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retained = tc.retained
			st := &promptLoopTurnState{proseFinish: tc.final}
			turn, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 20, false, st)
			testutil.FailErr(t, "build provider request", err)
			if got := turn.Req.ToolsCallable(); got != tc.wantTools {
				t.Fatalf("callable = %v, want %v", got, tc.wantTools)
			}
			if len(turn.Req.Tools) == 0 {
				t.Fatal("dropped the tool definitions")
			}
			if got := slices.Contains(st.offeredToolNames, "request_tools"); got != tc.wantTools {
				t.Fatalf("offered names = %v, want request_tools offered = %v", st.offeredToolNames, tc.wantTools)
			}
		})
	}
}

// A coordinator's final prose turn keeps its tool definitions, which providers
// validate tool history against, and forbids calling them; it renders no tool
// procedures. A worker's final turn still offers its completion tool.
func TestProseFinishTurnForbidsCoordinatorToolUse(t *testing.T) {
	procedures := 0
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "submit_verdict"}}},
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedures: func(context.Context, *api.Session, prompts.Reader) (string, error) {
					procedures++
					return "procedure", nil
				},
			},
		},
	})
	sess := &api.Session{ID: "closeout", AgentType: prompts.CoordinatorProfileID, WorkspacePath: "/tmp/repo", Posture: api.SessionPostureBuild}
	history := []api.Message{{Role: api.MessageRoleSystem, Content: "charter", ContextPinned: true}, {Role: api.MessageRoleUser, Content: "survey"}}
	st := &promptLoopTurnState{proseFinish: true}
	turn, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 3, 20, false, st)
	testutil.FailErr(t, "build closeout request", err)
	if turn.Req.ToolUse != modelcall.ToolUseForbidden || len(turn.Req.Tools) == 0 {
		t.Fatalf("closeout tool use = %d with %d tools, want forbidden with definitions kept", turn.Req.ToolUse, len(turn.Req.Tools))
	}
	if procedures != 0 {
		t.Fatal("a turn that forbids tool use rendered tool procedures")
	}
	if st.offeredToolNames == nil || len(st.offeredToolNames) != 0 {
		t.Fatalf("offered names = %v, want an empty settled set", st.offeredToolNames)
	}
}

func TestToolProceduresSurviveContextFit(t *testing.T) {
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedures: func(context.Context, *api.Session, prompts.Reader) (string, error) { return "runner procedure", nil },
			},
		},
	})
	history := []api.Message{{Role: api.MessageRoleSystem, Content: "charter", ContextPinned: true}}
	for range 50 {
		history = append(history, api.Message{Role: api.MessageRoleAssistant, Content: strings.Repeat("old context ", 100)})
	}
	history = append(history, api.Message{Role: api.MessageRoleUser, Content: "current request"})
	got, err := loop.Tools.appendToolProcedures(t.Context(), &api.Session{}, testCoordinatorReader(t, "command"), history)
	testutil.FailErr(t, "append procedures", err)
	fitted := compaction.DeterministicFitWithReserve(t.Context(), compaction.CompactionConfig{KeepRecentMessages: 2}, compaction.ContextMessagesFromAPI(got), 100, 0)
	found := false
	for _, msg := range fitted {
		if msg.Content == "runner procedure" {
			found = true
		}
	}
	if !found || len(fitted) >= len(got) {
		t.Fatal("context fit did not retain the procedure while dropping old context")
	}
}

func TestToolProcedureRenderFailureStopsRequest(t *testing.T) {
	want := errors.New("template unavailable")
	loop := NewPromptLoop(PromptLoopDeps{
		Context: ContextDeps{
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedures: func(context.Context, *api.Session, prompts.Reader) (string, error) { return "", want },
			},
		},
	})
	_, err := loop.Tools.appendToolProcedures(t.Context(), &api.Session{}, testCoordinatorReader(t, "command"), nil)
	if !errors.Is(err, want) {
		t.Fatalf("render failure = %v", err)
	}
}

func TestDeferredToolPreLoadSchemaMatchesPostLoadRequestUnderNarrowing(t *testing.T) {
	rawCommandSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"command": map[string]any{"type": "string"},
			"capability_request": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"process_control": map[string]any{"type": "object"},
					"host_execution":  map[string]any{"type": "object"},
				},
			},
		},
	}
	rawTaskSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"agent_type": map[string]any{"type": "string", "enum": []string{"code-reviewer", "implementer"}},
		},
	}
	active := map[string]bool{}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{
				{Name: "request_tools", ArgsSchema: map[string]any{"type": "object", "properties": map[string]any{"need": map[string]any{"type": "string"}}}},
				{Name: "command", Deferred: true, ArgsSchema: toolschema.PruneCommandReadOnlySchema(rawCommandSchema)},
				{Name: "task", Deferred: true, ArgsSchema: rawTaskSchema},
			}},
			LoadedTools:      func(string) map[string]bool { return active },
			ProjectRootCount: func(context.Context, *api.Session) (int, error) { return 1, nil },
			BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return history, nil
			},
		},
	})
	history := []api.Message{{Role: api.MessageRoleUser, Content: "inspect"}}

	workerSess := &api.Session{ID: "worker-narrow", AgentType: "explore_readonly", ParentSessionID: "parent", WorkspacePath: "/tmp/repo"}
	st1 := &promptLoopTurnState{}
	turn1, err := loop.Model.buildTurnRequest(t.Context(), workerSess, workerSess.ID, history, "explore_readonly", 0, 20, false, st1)
	testutil.FailErr(t, "pre-load worker request", err)
	st1.turnToolPlan = turn1.ToolPlan
	preReach := st1.requestReach()
	if preReach.Status("command") != toolreach.Loadable || !preReach.AcceptsField("command", "command") || preReach.AcceptsField("command", "capability_request.process_control") {
		t.Fatalf("unexpected pre-load command reach/fields: status=%d", preReach.Status("command"))
	}
	preCmdSchema, _ := preReach.ToolSchema("command")

	active["command"] = true
	st2 := &promptLoopTurnState{}
	turn2, err := loop.Model.buildTurnRequest(t.Context(), workerSess, workerSess.ID, history, "explore_readonly", 1, 20, false, st2)
	testutil.FailErr(t, "post-load worker request", err)
	st2.turnToolPlan = turn2.ToolPlan
	postReach := st2.requestReach()
	postCmdSchema, ok := postReach.ToolSchema("command")
	if !ok || postReach.Status("command") != toolreach.Callable || !reflect.DeepEqual(preCmdSchema, postCmdSchema) {
		t.Fatalf("pre-load command schema %#v != post-load schema %#v", preCmdSchema, postCmdSchema)
	}

	active = map[string]bool{}
	coordAsk := &api.Session{ID: "coord-ask-narrow", AgentType: prompts.CoordinatorProfileID, Mode: api.SessionModeAsk, Posture: api.SessionPostureBuild, WorkspacePath: "/tmp/repo"}
	frame := inject.CoordinatorTurnFrame{Roster: &inject.AgentRoster{Effective: []string{"code-reviewer", "implementer"}}}
	stAsk1 := &promptLoopTurnState{}
	stAsk1.coordinatorFrame, stAsk1.coordinatorFrameReady = frame, true
	turnAsk1, err := loop.Model.buildTurnRequest(t.Context(), coordAsk, coordAsk.ID, history, prompts.CoordinatorProfileID, 0, 20, false, stAsk1)
	testutil.FailErr(t, "pre-load ask coordinator request", err)
	stAsk1.turnToolPlan = turnAsk1.ToolPlan
	preAskReach := stAsk1.requestReach()
	if preAskReach.Status("task") != toolreach.Loadable || !preAskReach.AcceptsEnumValue("task", "agent_type", "code-reviewer") || preAskReach.AcceptsEnumValue("task", "agent_type", "implementer") {
		t.Fatalf("pre-load ask task enum did not apply read-only spawn narrowing: status=%d", preAskReach.Status("task"))
	}
	preTaskSchema, _ := preAskReach.ToolSchema("task")

	active["task"] = true
	stAsk2 := &promptLoopTurnState{}
	stAsk2.coordinatorFrame, stAsk2.coordinatorFrameReady = frame, true
	turnAsk2, err := loop.Model.buildTurnRequest(t.Context(), coordAsk, coordAsk.ID, history, prompts.CoordinatorProfileID, 1, 20, false, stAsk2)
	testutil.FailErr(t, "post-load ask coordinator request", err)
	stAsk2.turnToolPlan = turnAsk2.ToolPlan
	postTaskSchema, ok := stAsk2.requestReach().ToolSchema("task")
	if !ok || !reflect.DeepEqual(preTaskSchema, postTaskSchema) {
		t.Fatalf("pre-load ask task schema %#v != post-load schema %#v", preTaskSchema, postTaskSchema)
	}
}

// The request's projected schemas reach the procedures through its Reader:
// a partial map certifies fields only for the tools it names.
func TestAppendToolProceduresRenderTheReaderProjectedSchemas(t *testing.T) {
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "load anchor registry", err)
	t.Cleanup(anchor.SetAnchorsFor(func(context.Context, string) *anchor.Registry { return reg }))
	renderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ModuleRoot: configlayout.FindModuleRoot(),
	}))
	narrowedTerminal := map[string]any{
		"type":       "object",
		"properties": map[string]any{"socks_proxy": map[string]any{"type": "boolean"}},
	}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedures: func(ctx context.Context, sess *api.Session, reader prompts.Reader) (string, error) {
					return inject.RenderToolProceduresBlock(ctx, renderer, sess.ID, reader)
				},
			},
		},
	})
	turn := TurnTools{ProfileID: "implement", Plan: toolsurface.Compile([]string{"terminal_open", "command"}, nil)}
	callable := []tools.ToolMeta{{Name: "terminal_open", ArgsSchema: narrowedTerminal}, {Name: "command"}}
	reader, err := loop.Context.requestReader(t.Context(), &api.Session{ID: "s", ParentSessionID: "p"}, turn, callable)
	testutil.FailErr(t, "request reader", err)
	out, err := loop.Tools.appendToolProcedures(t.Context(), &api.Session{ID: "s"}, reader, []api.Message{{Role: api.MessageRoleUser, Content: "hi"}})
	testutil.FailErr(t, "append partial schemas", err)
	facts := reader.Facts()
	if got, _ := facts["runner_socks_proxy_tools"].([]string); !slices.Equal(got, []string{"terminal_open"}) {
		t.Fatalf("runner_socks_proxy_tools = %v, want [terminal_open]", got)
	}
	if got, _ := facts["runner_capability_request_tools"].([]string); len(got) != 0 {
		t.Fatalf("runner_capability_request_tools = %v, want empty", got)
	}
	if facts["can_command_verify"] != true {
		t.Fatalf("can_command_verify = %v, want true", facts["can_command_verify"])
	}
	if len(out) != 2 || out[0].Kind == "" && out[0].ID != "host-tool-procedures" {
		t.Fatalf("procedures not delivered: %+v", out)
	}
}

func testCoordinatorReader(t *testing.T, offered ...string) prompts.Reader {
	t.Helper()
	host, err := testHostFacts(t.Context(), &api.Session{}, prompts.CoordinatorProfileID)
	testutil.FailErr(t, "host facts", err)
	reader, err := prompts.NewReader(host, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Plan:      toolsurface.Compile(offered, nil),
		Offered:   offered,
	})
	testutil.FailErr(t, "reader", err)
	return reader
}

func TestCitationRepairQuestionCannotParkOrConsumeRetainedAnswer(t *testing.T) {
	const report = "The app rendered its home screen and displayed the expected title."
	retained := guidance.RetainedCloseout{Active: true, CitationRepair: true, Attempt: 1, Draft: guidance.ParseCloseoutDraft(report, citationmd.Options{}), Revision: 2}
	registry := toolstest.NewRegistry()
	testutil.FailErr(t, "register evidence read", registry.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) { return "observed", nil }))
	asks := 0
	testutil.FailErr(t, "register interaction owner", registry.Register("ask_user", func(context.Context, map[string]any, tools.ToolContext) (string, error) { asks++; return "park", nil }))
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{Tools: registry, Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "recall"}, {Name: "ask_user"}, {Name: "request_tools"}}}, BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
			return h, nil
		}},
		Closeout: CloseoutDeps{CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout { return retained }, CloseoutTrackingDeps: CloseoutTrackingDeps{ResumeCloseoutWork: func(context.Context, string) { retained = guidance.RetainedCloseout{} }}},
	})
	sess := &api.Session{ID: "repair", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild, Mode: api.SessionModeAsk, WorkspacePath: t.TempDir()}
	h := []api.Message{{Role: api.MessageRoleUser, Content: "Report the outcome"}}
	state := &promptLoopTurnState{}
	state.coordinatorFrameReady = true
	state.coordinatorFrame.RunContext.RunID = "run"
	state.coordinatorFrame.RunContext.PhaseCoordinatorSurface = "implement_routing"
	req, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, h, prompts.CoordinatorProfileID, 0, 20, false, state)
	testutil.FailErr(t, "build repair request", err)
	names := offeredToolNames(req.Req.Tools)
	call := api.ToolCall{ID: "ask", Name: "ask_user", Args: map[string]any{"prompt": "?"}}
	loop.Closeout.retireBeforeEffects(t.Context(), sess.ID, state, []api.ToolCall{call})
	state.turnToolPlan = req.ToolPlan
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}}
	applyTurnStateToToolContext(t.Context(), &tc, h, req.SurfaceID, state)
	result := loop.Tools.executeToolCall(t.Context(), sess, sess.ID, "", h, call, tc, nil, 0, "", api.CoordinatorRunContext{})
	loop.Closeout.retireAfterCommands(t.Context(), sess.ID, state, []api.ToolCall{call}, h, "assistant")
	if result.reject == nil || result.reject.Code() != policycode.AskUserDuringCitationRepair || result.invoked || asks != 0 || !retained.Active || retained.Revision != 2 || retained.Draft.Parsed.Source != report {
		t.Fatalf("question count %d, retained %+v, result %+v", asks, retained, result.reject)
	}
	loop.Closeout.resumeWork(t.Context(), sess.ID, state)
	req, err = loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, h, prompts.CoordinatorProfileID, 1, 20, false, state)
	testutil.FailErr(t, "build resumed request", err)
	if resumed := offeredToolNames(req.Req.Tools); !slices.Equal(names, resumed) || !slices.Contains(names, "ask_user") {
		t.Fatalf("tool list changed with the repair: %v, then %v", names, resumed)
	}
	applyTurnStateToToolContext(t.Context(), &tc, h, req.SurfaceID, state)
	if denied := turnDenialCode(sess, &tc, "ask_user"); !denied.IsZero() {
		t.Fatalf("question refused after the repair: %v", denied)
	}
}

func TestBuildTurnRequestCarriesStandingStateWithoutMutatingAcrossDiscardedPlans(t *testing.T) {
	activations := []modelcall.StandingActivation{{ID: 1, Tools: []string{"task"}}}
	surfaceState := surface.ImplementSessionState{WorkersInFlight: 2}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}, {Name: "task", Deferred: true}}},
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return append([]api.Message{{Role: api.MessageRoleSystem, Content: "standing", PromptCacheBreakpoint: api.PromptCacheTierStanding}}, h...), nil
			},
			ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState { return surfaceState },
			StandingActivations:   func(string) []modelcall.StandingActivation { return activations },
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedureInputs: func(ctx context.Context, _ prompts.Reader, activated []string) ([]string, error) {
					if err := ctx.Err(); err != nil {
						return nil, err
					}
					return activated, nil
				},
			},
		},
	})
	sess := &api.Session{ID: "standing-state", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir()}
	history := []api.Message{{Role: api.MessageRoleUser, Content: "investigate"}}

	// Building and discarding a plan must not consume activations or advance surface state.
	discarded, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 10, false, &promptLoopTurnState{})
	testutil.FailErr(t, "build discarded plan", err)
	rebuilt, err := loop.Model.buildTurnRequest(t.Context(), sess, sess.ID, history, prompts.CoordinatorProfileID, 0, 10, false, &promptLoopTurnState{})
	testutil.FailErr(t, "build rebuilt plan", err)

	if discarded.Req.Provenance.Standing.SurfaceID == "" || discarded.Req.Provenance.Standing.SurfaceID != rebuilt.Req.Provenance.Standing.SurfaceID {
		t.Fatalf("surface mismatch across discarded/rebuilt plans: %q vs %q", discarded.Req.Provenance.Standing.SurfaceID, rebuilt.Req.Provenance.Standing.SurfaceID)
	}
	if !reflect.DeepEqual(discarded.Req.Provenance.Standing.Activations, activations) || !reflect.DeepEqual(rebuilt.Req.Provenance.Standing.Activations, activations) {
		t.Fatalf("activations mutated across discarded/rebuilt plans: discarded=%+v rebuilt=%+v", discarded.Req.Provenance.Standing.Activations, rebuilt.Req.Provenance.Standing.Activations)
	}
	if got := rebuilt.Req.Provenance.Standing.ProcedureTools([]string{"task"}); !slices.Equal(got, []string{"task"}) {
		t.Fatalf("ProcedureTools = %v, want [task]", got)
	}
}

// Building a request judges no procedures. The one judgment a later change needs
// reads the tools that request offered, also after its turn was canceled.
func TestBuiltRequestJudgesProceduresOnlyWhenAsked(t *testing.T) {
	judged := 0
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "command"}, {Name: "request_tools"}}},
			BuildMessages: func(_ context.Context, _ *api.Session, h []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
				return h, nil
			},
			ImplementSessionState: func(context.Context, *api.Session) surface.ImplementSessionState {
				return surface.ImplementSessionState{WorkersInFlight: 2}
			},
			StandingActivations: func(string) []modelcall.StandingActivation {
				return []modelcall.StandingActivation{{ID: 1, Authority: modelcall.StandingAuthorityRequestTools, Tools: []string{"command"}}}
			},
			ContextSurfaceDeps: ContextSurfaceDeps{
				ToolProcedureInputs: func(ctx context.Context, reader prompts.Reader, asked []string) ([]string, error) {
					judged++
					if !slices.Contains(reader.Offered(), "command") {
						t.Errorf("reader offers %v", reader.Offered())
					}
					return asked, ctx.Err()
				},
			},
		},
	})
	sess := &api.Session{ID: "judged-tools", AgentType: prompts.CoordinatorProfileID, Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir()}
	ctx, cancel := context.WithCancel(t.Context())
	req, err := loop.Model.buildTurnRequest(ctx, sess, sess.ID, []api.Message{{Role: api.MessageRoleUser, Content: "investigate"}}, prompts.CoordinatorProfileID, 0, 10, false, &promptLoopTurnState{})
	cancel()
	testutil.FailErr(t, "build request", err)
	if judged != 0 {
		t.Fatalf("building a request judged procedures %d times", judged)
	}
	if got := req.Req.Provenance.Standing.ProcedureTools([]string{"command"}); !slices.Equal(got, []string{"command"}) || judged != 1 {
		t.Fatalf("judged %d times: %v", judged, got)
	}
}
