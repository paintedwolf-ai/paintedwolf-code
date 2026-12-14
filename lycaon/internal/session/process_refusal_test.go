package session

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func refusalObservation() confine.Observation {
	return confine.Observation{Applied: true, Running: true, Refusals: confine.SandboxRefusals{
		Witness: confine.WitnessIncomplete, Omitted: 4,
		Refusals: []confine.SandboxRefusal{{Operation: "network-bind", Target: "/tmp/user.sock", Process: "limactl", Count: 2, Recovery: confine.RecoverHostExecution},
			{Operation: "file-write-create", Target: "/outside/file", Process: "touch", Count: 1, Recovery: confine.RecoverWriteRoot, Grant: "/outside"}},
	}}
}

func assertRefusalDigest(t *testing.T, digest string) {
	t.Helper()
	for _, want := range []string{
		"handle=command-1", "tool=command", "command=vm start", "sandbox_refusals:",
		"network-bind /tmp/user.sock (limactl) count=2 recovery=host_execution",
		"file-write-create /outside/file (touch) count=1 recovery=write_root grant=/outside",
		"sandbox_refusals_omitted=4", "sandbox_refusal_witness=incomplete",
	} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest missing %q: %s", want, digest)
		}
	}
}

func TestHandleCommandRefusalWakesWithDigest(t *testing.T) {
	cases := []struct {
		name      string
		offered   []string
		jobOutput bool
	}{
		{"unknown", nil, false},
		{"none", []string{}, false},
		{"recall_without_job_output", []string{"recall"}, false},
		{"recall_job_output", []string{"recall"}, true},
		{"command_stop", []string{"command_stop"}, false},
		{"recall_job_output+command_stop", []string{"recall", "command_stop"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testHandleCommandRefusalWakesWithDigest(t, tc.offered, tc.jobOutput)
		})
	}
}

func testHandleCommandRefusalWakesWithDigest(t *testing.T, offered []string, jobOutput bool) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.Processes.ToolPolicy = newPostToolGuidanceManager(t).ToolPolicy
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create waiting session", err)
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	reports := make(chan anchor.Envelope, 1)
	deps := mgr.Coordinator.Loop.Build()
	deps.HostWakeActionable = func(context.Context, loopwake.HostWakeActionableInput) api.WakeReason { return "" }
	deps.QueueInform = func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
		if inform == anchor.ProcessRefused {
			reports <- env
		}
	}
	loop.SetDeps(deps)
	loop.Waits.EnterSleep(t.Context(), sess.ID, time.Time{}, "waiting for command",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{"command-1"}, loopwake.SleepMoverHost)
	ctx := t.Context()
	if offered != nil {
		reach := toolreach.Offered(offered)
		if jobOutput {
			reach = reach.WithRecallViews(map[string]bool{"job.output": true})
		}
		ctx = toolreach.WithRequest(ctx, reach)
	}
	mgr.Processes.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
		SessionID: sess.ID, Handle: "command-1", OriginTool: "command", Mode: bgprocess.JobModeBackground,
		StartedAt: time.Now(), Unshown: 2, Stages: []hostcmd.StageResult{{Command: "vm start"}}, Observation: refusalObservation(),
	})
	if loop.Waits.IsSleeping(sess.ID) {
		t.Fatal("refusal left the matching process wait asleep")
	}
	select {
	case env := <-reports:
		assertRefusalDigest(t, env.CommandRefusalDigest)
		profiles, err := sandbox.LoadToolProfiles()
		testutil.FailErr(t, "LoadToolProfiles", err)
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			RootCount: 1,
			WebSearch: true,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			Declared:  true,
		})
		testutil.FailErr(t, "NewReader coordinator", err)
		engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
		text, err := engine.RenderKick(t.Context(), reader, "coordinator-process-refused", map[string]any{"command_refusal": env.CommandRefusalDigest})
		testutil.FailErr(t, "render process refusal wake", err)
		wantJobOutput := jobOutput && tools.ToolOffered(ctx, "recall")
		if strings.Contains(text, "recall") != wantJobOutput {
			t.Errorf("wake recall(job.output) mismatch (want=%v): %s", wantJobOutput, text)
		}
		if strings.Contains(text, "command_stop") != tools.ToolOffered(ctx, "command_stop") {
			t.Errorf("wake recommends unavailable control command_stop: %s", text)
		}
		for _, required := range []string{"Do not start replacement work while this job is running"} {
			if !strings.Contains(text, required) {
				t.Errorf("wake lost %q: %s", required, text)
			}
		}
		if tools.ToolOffered(ctx, "command_stop") && !strings.Contains(text, "observe its exit") {
			t.Errorf("stop guidance omitted observed exit: %s", text)
		}
		if strings.Contains(text, "capability_request.host_execution") || strings.Contains(text, "capability_request.write_root") {
			t.Errorf("wake invented a retry recipe without invocation arguments: %s", text)
		}
		if strings.Contains(text, "and rerun it") {
			t.Errorf("wake bypassed observed exit: %s", text)
		}
		if !strings.Contains(env.CommandRefusalDigest, "state=running") || !strings.Contains(env.CommandRefusalDigest, "unshown_refusals=2") {
			t.Fatalf("refusal lost running state: %s", env.CommandRefusalDigest)
		}
	case <-t.Context().Done():
		t.Fatal("refusal wake omitted the report")
	}
	loop.Turns.WaitForAsyncTurns(t.Context())
}

func TestCommandCompletionDigestIncludesRefusalsAndTimeout(t *testing.T) {
	completion := bgprocess.Completion{Handle: "command-1", OriginTool: "command", Mode: bgprocess.JobModeBackground,
		TerminationReason: bgprocess.TerminationTimedOut, ExitCode: -1,
		Stages: []hostcmd.StageResult{{Command: "vm start"}}, Observation: refusalObservation(), Tail: "still waiting"}
	digest := processcontrol.CommandCompletionDigest(completion)
	assertRefusalDigest(t, digest)
	for _, want := range []string{"termination=timed_out", "exit_code=-1", "tail:\nstill waiting"} {
		if !strings.Contains(digest, want) {
			t.Errorf("completion missing %q: %s", want, digest)
		}
	}
}

func TestWaitEndedTextRetainsTheProcessReport(t *testing.T) {
	for _, tc := range []struct{ outcome, report string }{
		{"satisfied", "handle=command-1 termination=timed_out exit_code=-1"},
		{"refused", "handle=command-1 state=running\nsandbox_refusals:\n- network-bind /tmp/user.sock"},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			text := loopwake.WaitEndedText(awaitstore.Condition{Kind: "process_done", Outcome: tc.outcome, Report: tc.report})
			if !strings.Contains(text, tc.report) {
				t.Fatalf("resumed prompt lost the process report: %s", text)
			}
		})
	}
}

func TestMixedPathRecoveryKeepsTerminalPathsOutsideRequestedGrants(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	for _, access := range []struct {
		operation, code           string
		grantLayer, terminalLayer confine.FloorLayer
		recovery                  confine.RefusalRecovery
	}{
		{"file-read-data", "SANDBOX_TRY_READ_PATH", confine.FloorReadKeyMaterial, confine.FloorReadControlPlane, confine.RecoverReadPath},
		{"file-write-data", "SANDBOX_TRY_WRITE_ROOT", confine.FloorOutsideWriteRoots, confine.FloorControlPlane, confine.RecoverWriteRoot},
	} {
		for _, running := range []bool{false, true} {
			for offered := 0; offered < 4; offered++ {
				names := []string{}
				if offered&1 != 0 {
					names = append(names, "recall")
				}
				if offered&2 != 0 {
					names = append(names, "command_stop")
				}
				obs := confine.Observation{Applied: true, Running: running, Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
					{Operation: access.operation, Target: "/requestable/file", Grant: "/requestable/file", Layer: access.grantLayer, Recovery: access.recovery},
					{Operation: access.operation, Target: "/host/control", Layer: access.terminalLayer, Recovery: confine.RecoverNone},
				}}}
				if !running {
					obs.FailedStages = []string{"fixture"}
				}
				reach := toolreach.Offered(names)
				if offered&1 != 0 {
					reach = reach.WithRecallViews(map[string]bool{"job.output": true})
				}
				ctx := toolreach.WithRequest(t.Context(), reach)
				text, facts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: t.Name()}, "command", nil, "{}", 1, guidance.ToolResultFacts{Confine: obs})
				if !facts.HasCode(access.code) || facts.HasCode("SANDBOX_TERMINAL_PATH_REFUSED") {
					t.Fatalf("the requestable remedy did not decide mixed refusals: %s", text)
				}
				for _, want := range []string{"/requestable/file", "/host/control"} {
					if !strings.Contains(text, want) {
						t.Errorf("missing %q: %s", want, text)
					}
				}
				if strings.Count(text, "/host/control") != 1 {
					t.Errorf("terminal path repeated in recovery copy: %s", text)
				}
				for i, control := range []string{"recall", "command_stop"} {
					if strings.Contains(text, "`"+control+"(") != (running && offered&(1<<i) != 0) {
						t.Errorf("control %s running=%v offered=%v: %s", control, running, names, text)
					}
				}
				// Unavailable-view control: generic recall without job.output must not suggest recall(job.output).
				if running && offered&1 != 0 {
					noViewCtx := toolreach.WithRequest(t.Context(), toolreach.Offered(names))
					noViewText, _ := mgr.ToolPolicy.AfterTool(noViewCtx, &api.Session{ID: t.Name()}, "command", nil, "{}", 1, guidance.ToolResultFacts{Confine: obs})
					if strings.Contains(noViewText, "`recall(") {
						t.Errorf("generic recall without job.output suggested recall: %s", noViewText)
					}
				}
			}
		}
	}
}

func TestCommandCompletionWakesWorkerProcessWait(t *testing.T) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	parent, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	sess, err := sessionStore.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{AgentType: "repo-researcher"})
	testutil.FailErr(t, "create waiting worker session", err)
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	loop.Waits.EnterSleep(t.Context(), sess.ID, time.Time{}, "waiting for command completion",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{"command-1"}, loopwake.SleepMoverHost)
	mgr.Processes.HandleCommandCompletion(t.Context(), bgprocess.Completion{SessionID: sess.ID, Handle: "other"})
	if !loop.Waits.IsSleeping(sess.ID) {
		t.Fatal("unrelated completion broke worker wait")
	}
	mgr.Processes.HandleCommandCompletion(t.Context(), bgprocess.Completion{SessionID: sess.ID, Handle: "command-1"})
	if loop.Waits.IsSleeping(sess.ID) {
		t.Fatal("worker wait ignored command completion")
	}
}

func TestAutoNameProjectIdempotentOnReplay(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()

	reg := project.NewSQLRegistry(sessionFixture.DB())
	p, err := reg.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create project", err)

	store := sessionFixture
	mock := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".*", Text: "ok"},
	}})
	mgr := NewHost(store, Models{Client: mock, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetProjectRegistry(reg)
	hub := events.NewMemoryHub()
	mgr.SetEventPublisher(&events.Publisher{Hub: hub, Lookup: project.ScopeLookup{Registry: reg}})

	sess, err := mgr.Chats.CreateForProject(ctx, p.ID, api.SessionPostureBuild)
	testutil.FailErr(t, "create session", err)

	userText := "Build a CLI todo tracker with SQLite persistence"

	eventsCh, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: p.ID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsubscribe()

	mgr.Chats.Naming.ProjectFromPrompt(ctx, sess, userText)
	mgr.Chats.Naming.ProjectFromPrompt(ctx, sess, userText)
	hub.FlushDebounced()

	got, err := reg.Get(ctx, p.ID)
	testutil.FailErr(t, "get project", err)
	want := project.NameProject(ctx, nil, userText)
	if got.Name != want {
		t.Fatalf("name = %q want %q", got.Name, want)
	}

	updated := 0
	for {
		select {
		case envelope := <-eventsCh:
			if envelope.Topic != api.EventTopicProject {
				continue
			}
			var ev api.ProjectEvent
			if err := json.Unmarshal(envelope.Data, &ev); err != nil {
				testutil.FailErr(t, "decode project event", err)
			}
			if ev.Action == api.ProjectEventUpdated {
				updated++
			}
		default:
			if updated != 1 {
				t.Fatalf("project.updated count = %d want 1", updated)
			}
			return
		}
	}
}

func TestInterruptedToolProjectionRetainsIdentityAcrossRecoveryPaths(t *testing.T) {
	for _, scoped := range []bool{false, true} {
		name := "startup"
		if scoped {
			name = "session stop"
		}
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "interrupted-identity.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			st := store.NewSQL(database)
			manager := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
			recorder := invocation.NewSQLRecorder(database)
			manager.SetInvocationRecorder(recorder)
			sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create interrupted session", err)
			for _, tool := range []string{"read", "command", "http_request"} {
				seedInterruptedTool(t, st, recorder, sess.ID, tool)
			}
			_, err = recorder.InterruptRunning(t.Context())
			testutil.FailErr(t, "interrupt tool owners", err)
			for range 2 {
				if scoped {
					err = manager.Stops.Recovery.ReconcileToolResults(t.Context(), sess.ID)
				} else {
					err = manager.Stops.Recovery.RecoverSettledToolResults(t.Context())
				}
				testutil.FailErr(t, "recover tool projections", err)
			}
			messages, err := st.Transcript.GetMessages(t.Context(), sess.ID)
			testutil.FailErr(t, "read recovered transcript", err)
			assertRecoveredToolIdentities(t, messages)
		})
	}
}

func seedInterruptedTool(t *testing.T, st *store.Repositories, recorder *invocation.SQLRecorder, sessionID, tool string) {
	t.Helper()
	contract, ok := toolcontract.Lookup(tool)
	if !ok {
		t.Fatalf("missing tool contract %s", tool)
	}
	testutil.FailErr(t, "append tool request", st.Transcript.AppendMessages(t.Context(), sessionID, api.Message{
		ID: "assistant-" + tool, Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-" + tool, Name: tool}},
	}))
	_, err := recorder.Begin(t.Context(), invocation.Start{
		ProjectID: testdbseed.DefaultProjectID, SessionID: sessionID,
		AssistantMessageID: "assistant-" + tool, ToolCallID: "call-" + tool,
		ToolName: tool, Contract: contract, Args: map[string]any{},
	})
	testutil.FailErr(t, "begin tool receipt", err)
}

func assertRecoveredToolIdentities(t *testing.T, messages []api.Message) {
	t.Helper()
	counts := make(map[string]int)
	for _, message := range messages {
		result := message.ToolResult
		if result == nil {
			continue
		}
		counts[result.Tool]++
		if result.AssistantMessageID != "assistant-"+result.Tool || result.ToolCallID != "call-"+result.Tool {
			t.Errorf("recovered result cannot join its call: %+v", result)
		}
		if result.Invocation == nil || result.Invocation.Status != api.InvocationStatusInterrupted {
			t.Errorf("recovered result lacks interrupted owner evidence: %+v", result)
		}
	}
	for _, tool := range []string{"read", "command", "http_request"} {
		if counts[tool] != 1 {
			t.Errorf("%s result count = %d, want one after replay", tool, counts[tool])
		}
	}
}

func TestSeveralRequestableRefusalsShareOneCapabilityRequest(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	obs := confine.Observation{Applied: true, FailedStages: []string{"fixture"}, Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: "file-read-data", Target: "/requestable/key", Grant: "/requestable/key", Layer: confine.FloorReadKeyMaterial, Recovery: confine.RecoverReadPath},
		{Operation: "file-write-data", Target: "/requestable/out", Grant: "/requestable/out", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot},
	}}}
	text, facts := mgr.ToolPolicy.AfterTool(t.Context(), &api.Session{ID: t.Name()}, "command", map[string]any{"command": "make install"}, "{}", 1, guidance.ToolResultFacts{Confine: obs})
	if !facts.HasCode("SANDBOX_TRY_CAPABILITIES") || facts.HasCode("SANDBOX_TRY_READ_PATH") || facts.HasCode("SANDBOX_TRY_WRITE_ROOT") {
		t.Fatalf("two requestable refusals did not resolve to one combined request: %s", text)
	}
	for _, want := range []string{"`capability_request.read_path`", "/requestable/key", "`capability_request.write_root`", "/requestable/out"} {
		if !strings.Contains(text, want) {
			t.Errorf("combined request missing %q: %s", want, text)
		}
	}
}

func TestEgressRefusalRidesWithTheCapabilityRemedy(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: t.Name()}
	obs := confine.StampRefusal("command", sess.ID,
		confine.Boundary{Applied: true, Network: confine.NetworkProxyOnly},
		confine.RefusalContext{MediatedNetwork: []confine.EgressHost{{Host: "blocked.test", Allowed: false}}},
	).Observation
	obs.FailedStages = []string{"fixture"}
	obs.Refusals = confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: "file-write-data", Target: "/requestable/out", Grant: "/requestable/out", Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot},
	}}
	text, facts := mgr.ToolPolicy.AfterTool(t.Context(), sess, "command", nil, "{}", 1, guidance.ToolResultFacts{Confine: obs})
	if !facts.HasCode("SANDBOX_TRY_WRITE_ROOT") || facts.HasCode("SANDBOX_BOUNDARY_REFUSED") {
		t.Fatalf("the remedy did not decide over the egress note: %s", text)
	}
	if !strings.Contains(text, "blocked.test") || !strings.Contains(text, "/requestable/out") {
		t.Fatalf("the remedy lost the refused destination or grant: %s", text)
	}
}

func TestHeldTerminalBuildRecovery(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	const output = `{"text":"sandbox-exec: sandbox_apply: Operation not permitted","running":true}`
	buildRefusal := confine.SandboxRefusal{Operation: "system-fsctl", Process: "swift-package", Recovery: confine.RecoverHostExecution}
	cacheRefusal := confine.SandboxRefusal{
		Operation: "file-write-create", Target: "/outside/cache/new", Grant: "/outside/cache",
		Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot,
	}
	for _, tc := range []struct {
		name, tool        string
		args              map[string]any
		recallViews       map[string]bool
		external, running bool
		refusals          []confine.SandboxRefusal
	}{
		{
			name:        "shell still open",
			tool:        "recall",
			args:        map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": "held"}}},
			recallViews: map[string]bool{"terminal.output": true},
			external:    true,
			running:     true,
			refusals:    []confine.SandboxRefusal{buildRefusal},
		},
		{"write refusal", "terminal_open", map[string]any{"id": "held"}, nil, true, true, []confine.SandboxRefusal{cacheRefusal}},
		{"terminal closed", "terminal_close", map[string]any{"id": "held"}, nil, true, false, []confine.SandboxRefusal{buildRefusal}},
		{"external execution unavailable", "terminal_snapshot", map[string]any{"id": "held"}, nil, false, true, []confine.SandboxRefusal{buildRefusal}},
		{"text alone", "terminal_send", map[string]any{"id": "held"}, nil, true, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reach := toolreach.Offered([]string{tc.tool, "command"}).WithProgramTable(toolreach.NewProgramTable(
				map[string]bool{"external": tc.external}, map[string]map[string]bool{"external": {"dispatch": tc.external}},
			))
			if len(tc.recallViews) > 0 {
				reach = reach.WithRecallViews(tc.recallViews)
			}
			ctx := toolreach.WithRequest(t.Context(), reach)
			observed := len(tc.refusals) > 0
			obs := confine.Observation{Applied: true, Running: tc.running, Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel, Refusals: tc.refusals,
			}}
			result, facts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "native-build"}, tc.tool, tc.args, output, 1, guidance.ToolResultFacts{Confine: obs})
			if facts.HasCode(isolation.CodeTerminalOperationRefused) != observed || strings.Contains(result, "only the failed step") != (observed && tc.external) {
				t.Fatalf("unexpected terminal recovery: %s", result)
			}
		})
	}
}

func TestRecallPostInvokeSandboxRefusalRoutingIsolation(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	writeRefusal := confine.SandboxRefusal{
		Operation: "file-write-create", Target: "/project/out/file.txt", Grant: "/project/out",
		Layer: confine.FloorOutsideWriteRoots, Recovery: confine.RecoverWriteRoot,
	}
	controlPlaneRefusal := confine.SandboxRefusal{
		Operation: "file-read-data", Target: "/host/control/store.db",
		Layer: confine.FloorReadControlPlane, Recovery: confine.RecoverNone,
	}
	obs := confine.Observation{
		Applied: true, Running: true, FailedStages: []string{"build"},
		Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{writeRefusal, controlPlaneRefusal}},
	}
	reach := toolreach.Offered([]string{"recall", "command", "command_stop", "terminal_open"}).
		WithRecallViews(map[string]bool{"job.output": true, "terminal.output": true}).
		WithProgramTable(toolreach.NewProgramTable(map[string]bool{"external": true}, map[string]map[string]bool{"external": {"dispatch": true}}))
	ctx := toolreach.WithRequest(t.Context(), reach)

	// 1. Authorized recall(terminal.output) fires terminal refusal ONLY, never command-job control-plane advice.
	termArgs := map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": "term-1"}}}
	_, termFacts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "iso-term"}, "recall", termArgs, "{}", 1, guidance.ToolResultFacts{Confine: obs})
	if !termFacts.HasCode(isolation.CodeTerminalOperationRefused) || termFacts.HasCode("SANDBOX_TERMINAL_PATH_REFUSED") {
		t.Fatalf("terminal.output routing leaked cross-domain policy: %+v", termFacts)
	}

	// 2. Authorized recall(job.output) fires command-job control-plane refusal ONLY, never terminal operation advice.
	jobArgs := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": "cmd-1", "cursor": 0}}}
	_, jobFacts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "iso-job"}, "recall", jobArgs, "{}", 1, guidance.ToolResultFacts{Confine: obs})
	if !jobFacts.HasCode("SANDBOX_TERMINAL_PATH_REFUSED") || jobFacts.HasCode(isolation.CodeTerminalOperationRefused) {
		t.Fatalf("job.output routing leaked cross-domain policy: %+v", jobFacts)
	}

	// 2b. Actual runtime providerwire RawSizedJSONObject args route identically.
	rawTermArgs, _, _, _ := providerwire.DecodeToolCallArguments(`{"record":{"view":"terminal.output","params":{"id":"term-raw"}}}`, false, true)
	_, rawTermFacts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "iso-raw-term"}, "recall", rawTermArgs, "{}", 1, guidance.ToolResultFacts{Confine: obs})
	if !rawTermFacts.HasCode(isolation.CodeTerminalOperationRefused) || rawTermFacts.HasCode("SANDBOX_TERMINAL_PATH_REFUSED") {
		t.Fatalf("raw providerwire terminal.output routing mismatch: %+v", rawTermFacts)
	}
	rawJobArgs, _, _, _ := providerwire.DecodeToolCallArguments(`{"record":{"view":"job.output","params":{"handle":"cmd-raw","cursor":0}}}`, false, true)
	_, rawJobFacts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "iso-raw-job"}, "recall", rawJobArgs, "{}", 1, guidance.ToolResultFacts{Confine: obs})
	if !rawJobFacts.HasCode("SANDBOX_TERMINAL_PATH_REFUSED") || rawJobFacts.HasCode(isolation.CodeTerminalOperationRefused) {
		t.Fatalf("raw providerwire job.output routing mismatch: %+v", rawJobFacts)
	}

	// 3. Withheld views, missing reach, and non-callable recall with a view grant
	// cannot trigger sandbox advice merely by naming a view in record.view.
	deniedContexts := map[string]context.Context{
		"withheld_view": toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"recall", "command", "command_stop", "terminal_open"}).
			WithRecallViews(map[string]bool{"held.call": true})),
		"missing_reach": t.Context(),
		"noncallable_recall_with_grant": toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "command_stop", "terminal_open"}).
			WithRecallViews(map[string]bool{"job.output": true, "terminal.output": true})),
	}
	for ctxLabel, deniedCtx := range deniedContexts {
		for argLabel, args := range map[string]map[string]any{
			"terminal": termArgs,
			"job":      jobArgs,
		} {
			_, deniedFacts := mgr.ToolPolicy.AfterTool(deniedCtx, &api.Session{ID: "iso-" + ctxLabel + "-" + argLabel}, "recall", args, "{}", 1, guidance.ToolResultFacts{Confine: obs})
			if deniedFacts.HasCode(isolation.CodeTerminalOperationRefused) || deniedFacts.HasCode("SANDBOX_TERMINAL_PATH_REFUSED") {
				t.Fatalf("%s/%s triggered sandbox refusal policy: %+v", ctxLabel, argLabel, deniedFacts)
			}
		}
	}

	// 4. Unrelated recall (query, held.call, flat legacy args) fires neither terminal nor command refusal policies.
	for label, args := range map[string]map[string]any{
		"query":     {"query": "something"},
		"held.call": {"record": map[string]any{"view": "held.call", "params": map[string]any{"handle": "h-1"}}},
		"flat_id":   {"id": "term-1"},
	} {
		_, unrelatedFacts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "iso-" + label}, "recall", args, "{}", 1, guidance.ToolResultFacts{Confine: obs})
		if unrelatedFacts.HasCode(isolation.CodeTerminalOperationRefused) || unrelatedFacts.HasCode("SANDBOX_TERMINAL_PATH_REFUSED") {
			t.Fatalf("unrelated recall (%s) triggered sandbox refusal policy: %+v", label, unrelatedFacts)
		}
	}
}
