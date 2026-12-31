package session

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/invocation"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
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
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// refusalObservation reports four distinct refusals more than one action lists.
func refusalObservation() confine.Observation {
	all := []confine.SandboxRefusal{
		{Operation: "network-bind", Target: "/tmp/user.sock", Process: "limactl", Count: 2, Recovery: confine.RecoverHostExecution},
		{Operation: "file-write-create", Target: "/outside/file", Process: "touch", Count: 1, Recovery: confine.RecoverWriteRoot, Grant: "/outside"},
	}
	for i := range 34 {
		all = append(all, confine.SandboxRefusal{Operation: "file-read-data", Target: fmt.Sprintf("/outside/%d", i), Process: "cat", Count: 1, Recovery: confine.RecoverHostExecution})
	}
	reported := confine.SandboxRefusals{Witness: confine.WitnessIncomplete, Refusals: all}
	return confine.Observation{Applied: true, Running: true, RunningHandle: "command-1", Refusals: reported.Merge(confine.SandboxRefusals{Witness: confine.WitnessIncomplete})}
}

func assertRefusalDigest(t *testing.T, handle, digest string) {
	t.Helper()
	for _, want := range []string{
		"handle=" + handle, "tool=command", "command=vm start", "sandbox_refusals:",
		"network-bind /tmp/user.sock (limactl) count=2 recovery=host_execution",
		"file-write-create /outside/file (touch) count=1 recovery=write_root grant=/outside",
		"sandbox_refusals_omitted=4", "sandbox_refusal_witness=incomplete",
	} {
		if !strings.Contains(digest, want) {
			t.Errorf("digest missing %q: %s", want, digest)
		}
	}
}

type refusalPolicy struct {
	*policyfacts.Service
	result guidance.ToolResultFacts
}

func (p *refusalPolicy) AfterToolMessage(ctx context.Context, sess *api.Session, tool string, args map[string]any, digest string, n int, facts guidance.ToolResultFacts) string {
	out, result := p.Service.AfterTool(ctx, sess, tool, args, digest, n, facts)
	p.result = result
	return out + result.HostNote
}

func assertJobControls(t *testing.T, handle string, facts guidance.ToolResultFacts, read, stop bool) {
	t.Helper()
	var reads, stops bool
	for _, item := range facts.Feedback {
		calls, _ := item.Details[api.ToolFeedbackNextCalls].([]toolreach.Call)
		for _, call := range calls {
			switch {
			case call.Tool == "command_output":
				reads = true
				if call.Partial || call.Args["handle"] != handle || call.Args["cursor"] != 0 {
					t.Errorf("invalid read: %+v", call)
				}
			case call.Program == "kill":
				stops = true
				if call.Partial || call.Args["command"] != toolreach.ProgramCall("kill", handle).Args["command"] {
					t.Errorf("invalid stop: %+v", call)
				}
			}
		}
	}
	if reads != read || stops != stop {
		t.Errorf("want read=%v stop=%v, got %+v", read, stop, facts.Feedback)
	}
}

func TestHandleCommandRefusalWakesWithDigest(t *testing.T) {
	for _, offered := range [][]string{nil, {}, {"command_output"}, {"command"}, {"command_output", "command"}} {
		t.Run(strings.Join(offered, "+"), func(t *testing.T) {
			testHandleCommandRefusalWakesWithDigest(t, offered)
		})
	}
}

func TestRefusalDigestOmittedTotalsRespectLostFlagAndZeroCount(t *testing.T) {
	emitDigest := func(t *testing.T, obs confine.Observation) string {
		t.Helper()
		sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
		mgr := NewHost(sessionStore, Models{Limits: settings.DefaultSessionLimits()}, nil)
		mgr.Processes.ToolPolicy = newPostToolGuidanceManager(t).ToolPolicy
		sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
		t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
		mgr.SetBackgroundRegistry(bg)
		handle, lease, _ := startRefusalProgram(t, bg, sess.ID)
		lease.setRefusals(obs.Refusals)
		loop := mgr.Coordinator.Runtime.CoordinatorLoop()
		reports := make(chan anchor.Envelope, 1)
		deps := mgr.Coordinator.Loop.Build()
		deps.HostWakeActionable = func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
		deps.QueueInform = func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
			if inform == anchor.ProcessRefused {
				reports <- env
			}
		}
		loop.SetDeps(deps)
		loop.Waits.EnterSleep(t.Context(), sess.ID, time.Time{}, "waiting for command",
			[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{handle}, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
		mgr.Processes.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{
			SessionID: sess.ID, Handle: handle, OriginTool: "command", Mode: bgprocess.JobModeBackground,
			StartedAt: time.Now(), Stages: []hostcmd.StageResult{{Command: "vm start"}},
		})
		env := testutil.Receive(t, "refusal envelope", reports)
		if env.CommandRefusal == nil {
			t.Fatal("refusal envelope omitted CommandRefusal")
		}
		return env.CommandRefusal(t.Context())
	}

	knownObs := refusalObservation()
	knownDigest := emitDigest(t, knownObs)
	if !strings.Contains(knownDigest, "sandbox_refusals_omitted=4") || strings.Contains(knownDigest, "sandbox_refusals_omitted=unknown") {
		t.Fatalf("known omitted digest = %q, want sandbox_refusals_omitted=4", knownDigest)
	}

	lostObs := refusalObservation()
	lostObs.Refusals.Lost = true
	lostDigest := emitDigest(t, lostObs)
	if !strings.Contains(lostDigest, "sandbox_refusals_omitted=unknown") || strings.Contains(lostDigest, "sandbox_refusals_omitted=4") {
		t.Fatalf("lost observations digest = %q, want sandbox_refusals_omitted=unknown (not 4)", lostDigest)
	}

	zeroObs := refusalObservation()
	zeroObs.Refusals.Omitted = nil
	zeroObs.Refusals.Lost = false
	zeroDigest := emitDigest(t, zeroObs)
	if strings.Contains(zeroDigest, "sandbox_refusals_omitted=") {
		t.Fatalf("zero omitted digest must not emit omitted marker: %q", zeroDigest)
	}
}

func testHandleCommandRefusalWakesWithDigest(t *testing.T, offered []string) {
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	policy := &refusalPolicy{Service: newPostToolGuidanceManager(t).ToolPolicy}
	mgr.Processes.ToolPolicy = policy
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create waiting session", err)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(bg)
	handle, lease, _ := startRefusalProgram(t, bg, sess.ID)
	lease.setRefusals(refusalObservation().Refusals)
	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	reports := make(chan anchor.Envelope, 1)
	deps := mgr.Coordinator.Loop.Build()
	deps.HostWakeActionable = func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
	deps.QueueInform = func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
		if inform == anchor.ProcessRefused {
			reports <- env
		}
	}
	loop.SetDeps(deps)
	loop.Waits.EnterSleep(t.Context(), sess.ID, time.Time{}, "waiting for command",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{handle}, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	ctx := t.Context()
	if offered != nil {
		ctx = toolreach.WithRequest(ctx, toolreach.Offered(offered).WithPrograms(func(name string) bool { return name == "kill" }))
	}
	mgr.Processes.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
		SessionID: sess.ID, Handle: handle, OriginTool: "command", Mode: bgprocess.JobModeBackground,
		StartedAt: time.Now(), Stages: []hostcmd.StageResult{{Command: "vm start"}},
	})
	if loop.Waits.IsSleeping(sess.ID) {
		t.Fatal("refusal left the matching process wait asleep")
	}
	select {
	case env := <-reports:
		if env.CommandRefusal == nil {
			t.Fatal("refusal envelope omitted CommandRefusal")
		}
		digest := env.CommandRefusal(ctx)
		assertRefusalDigest(t, handle, digest)
		assertJobControls(t, handle, policy.result, tools.ToolOffered(ctx, "command_output"), tools.ToolOffered(ctx, "command"))
		unshown := fmt.Sprintf("unshown_refusals=%d", len(refusalObservation().Refusals.Refusals))
		if !strings.Contains(digest, "state=running") || !strings.Contains(digest, unshown) {
			t.Fatalf("refusal lost running state: %s", digest)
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
	assertRefusalDigest(t, "command-1", digest)
	for _, want := range []string{"termination=timed_out", "exit_code=-1", "tail:\nstill waiting"} {
		if !strings.Contains(digest, want) {
			t.Errorf("completion missing %q: %s", want, digest)
		}
	}
}

func TestWaitEndedTextRetainsTheProcessReport(t *testing.T) {
	for _, tc := range []struct {
		outcome awaitstore.Outcome
		report  string
	}{
		{"satisfied", "handle=command-1 termination=timed_out exit_code=-1"},
		{"refused", "handle=command-1 state=running\nsandbox_refusals:\n- network-bind /tmp/user.sock"},
	} {
		t.Run(string(tc.outcome), func(t *testing.T) {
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
		operation                 string
		code                      policycode.Code
		grantLayer, terminalLayer confine.FloorLayer
		recovery                  confine.RefusalRecovery
	}{
		{"file-read-data", policycode.SandboxTryReadPath, confine.FloorReadKeyMaterial, confine.FloorReadControlPlane, confine.RecoverReadPath},
		{"file-write-data", policycode.SandboxTryWriteRoot, confine.FloorOutsideWriteRoots, confine.FloorControlPlane, confine.RecoverWriteRoot},
	} {
		for _, running := range []bool{false, true} {
			for offered := 0; offered < 4; offered++ {
				names := []string{}
				if offered&1 != 0 {
					names = append(names, "command_output")
				}
				if offered&2 != 0 {
					names = append(names, "command")
				}
				obs := confine.Observation{Applied: true, Running: running, Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
					{Operation: access.operation, Target: "/requestable/file", Grant: "/requestable/file", Layer: access.grantLayer, Recovery: access.recovery},
					{Operation: access.operation, Target: "/host/control", Layer: access.terminalLayer, Recovery: confine.RecoverNone},
				}}}
				if running {
					obs.RunningHandle = "command-1"
				} else {
					obs.FailedStages = []string{"fixture"}
				}
				ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names).WithPrograms(func(name string) bool { return name == "kill" }))
				text, facts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: t.Name()}, "command", nil, "{}", 1, guidance.ToolResultFacts{Confine: obs})
				text += facts.HostNote
				if !facts.HasCode(access.code) || facts.HasCode(policycode.SandboxTerminalPathRefused) {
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
				assertJobControls(t, "command-1", facts, running && offered&1 != 0, running && offered&2 != 0)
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
		[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{"command-1"}, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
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

	sess, err := sessionFixture.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: p.ID, Posture: api.SessionPostureBuild}, p.ID)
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
	text += facts.HostNote
	if !facts.HasCode(policycode.SandboxTryCapabilities) || facts.HasCode(policycode.SandboxTryReadPath) || facts.HasCode(policycode.SandboxTryWriteRoot) {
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
	text += facts.HostNote
	if !facts.HasCode(policycode.SandboxTryWriteRoot) || facts.HasCode(policycode.SandboxBoundaryRefused) {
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
		external, running bool
		refusals          []confine.SandboxRefusal
	}{
		{"shell still open", "terminal_read", true, true, []confine.SandboxRefusal{buildRefusal}},
		{"write refusal", "terminal_open", true, true, []confine.SandboxRefusal{cacheRefusal}},
		{"terminal closed", "terminal_close", true, false, []confine.SandboxRefusal{buildRefusal}},
		{"external execution unavailable", "terminal_snapshot", false, true, []confine.SandboxRefusal{buildRefusal}},
		{"text alone", "terminal_send", true, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reach := toolreach.Offered([]string{tc.tool, "command"}).WithProgramTable(toolreach.NewProgramTable(
				map[string]bool{"external": tc.external}, map[string]map[string]bool{"external": {"dispatch": tc.external}},
			))
			ctx := toolreach.WithRequest(t.Context(), reach)
			observed := len(tc.refusals) > 0
			obs := confine.Observation{Applied: true, Running: tc.running, Refusals: confine.SandboxRefusals{
				Witness: confine.WitnessKernel, Refusals: tc.refusals,
			}}
			result, facts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "native-build"}, tc.tool, map[string]any{"id": "held"}, output, 1, guidance.ToolResultFacts{Confine: obs})
			result += facts.HostNote
			if facts.HasCode(policycode.SandboxTerminalOperationRefused) != observed || strings.Contains(result, "only the failed step") != (observed && tc.external) {
				t.Fatalf("unexpected terminal recovery: %s", result)
			}
		})
	}
}

// TestQueuedRefusalReflectsLiveCommandExitAtWorkerDelivery verifies that when a
// command finishes between a refusal notice and turn delivery (both with and
// without a wait already taking the completion), the worker receives the
// refusal with the command's ended state rather than state=running.
func TestQueuedRefusalReflectsLiveCommandExitAtWorkerDelivery(t *testing.T) {
	for _, tc := range []struct {
		name            string
		waitTakesFinish bool
	}{
		{"ended before delivery", false},
		{"end already taken by wait", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
			mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
			mgr.Processes.ToolPolicy = newPostToolGuidanceManager(t).ToolPolicy

			parent, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create parent session", err)
			worker, err := sessionStore.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
			testutil.FailErr(t, "create worker session", err)

			completed := make(chan bgprocess.Completion, 1)
			bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
				Complete: func(cctx context.Context, c bgprocess.Completion) {
					mgr.Processes.HandleCommandCompletion(cctx, c)
					completed <- c
				},
				Refused: mgr.Processes.HandleCommandRefusal,
			})
			t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
			bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
			mgr.SetBackgroundRegistry(bg)

			handle, lease, _ := startRefusalProgram(t, bg, worker.ID)
			lease.setRefusals(refusalObservation().Refusals)

			// Refusal arrives while command is running and worker is not waiting yet.
			mgr.Processes.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
				SessionID:  worker.ID,
				Handle:     handle,
				OriginTool: "command",
				Mode:       bgprocess.JobModeBackground,
				StartedAt:  time.Now(),
				Stages:     []hostcmd.StageResult{{Command: "sleep 30"}},
			})

			loop := mgr.Coordinator.Runtime.CoordinatorLoop()
			waitTookEnd := make(chan anchor.Envelope, 1)
			if tc.waitTakesFinish {
				deps := mgr.Coordinator.Loop.Build()
				deps.HostWakeActionable = func(context.Context, loopwake.HostWakeActionableInput) (api.WakeReason, error) { return "", nil }
				deps.QueueInform = func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
					if inform == anchor.ProcessFinished {
						waitTookEnd <- env
					}
				}
				loop.SetDeps(deps)
				loop.Waits.EnterSleep(ctx, worker.ID, time.Time{}, "waiting for command end",
					[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{handle},
					loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
			}

			// Stop the command so it ends before the worker's next turn opens.
			_, err = bg.Lifecycle.Stop(worker.ID, handle, bgprocess.TerminationStoppedByAgent)
			testutil.FailErr(t, "stop command", err)
			select {
			case <-completed:
			case <-ctx.Done():
				t.Fatal("command completion did not fire")
			}
			if tc.waitTakesFinish {
				select {
				case <-waitTookEnd:
				case <-ctx.Done():
					t.Fatal("wait did not take command completion")
				}
			}

			// Deliver queued guidance at the worker's next turn and inspect what the worker receives.
			testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(ctx, worker.ID, nil))
			msgs, err := sessionStore.Transcript.GetMessages(ctx, worker.ID)
			testutil.FailErr(t, "get worker transcript", err)
			var refusalMsg string
			for _, m := range msgs {
				if strings.Contains(m.Content, "sandbox_refusals:") {
					refusalMsg = m.Content
					break
				}
			}
			if refusalMsg == "" {
				t.Fatalf("worker did not receive refusal report; transcript=%+v", msgs)
			}
			if !strings.Contains(refusalMsg, "state=finished") {
				t.Fatalf("delivered refusal did not report finished state: %s", refusalMsg)
			}
			if strings.Contains(refusalMsg, "state=running") {
				t.Fatalf("delivered refusal reported state=running after command ended: %s", refusalMsg)
			}
			if strings.Contains(refusalMsg, "Do not start replacement work while this job is running") {
				t.Fatalf("delivered refusal told worker the ended job is still running: %s", refusalMsg)
			}
			if strings.Contains(refusalMsg, "A running command job reported a sandbox refusal") {
				t.Fatalf("delivered refusal header claimed ended job is running: %s", refusalMsg)
			}
			loop.Turns.WaitForAsyncTurns(ctx)
		})
	}
}

// TestHandleCommandRefusalStoppedByPersonStaysUnshownUntilResume verifies that
// when a person stops the session while a refusal arrives, HandleCommandRefusal
// reports false (neither wait nor queue took it) so the refusal remains unshown
// when the session resumes.
func TestHandleCommandRefusalStoppedByPersonStaysUnshownUntilResume(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	loop.Waits.EnterSleep(ctx, sess.ID, time.Time{}, "waiting for command",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{"cmd-1"},
		loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	// Person stops the session before the refusal arrives.
	loop.Waits.StopSleep(ctx, sess.ID)

	notice := bgprocess.RefusalNotice{
		SessionID: sess.ID, Handle: "cmd-1", OriginTool: "command", Mode: bgprocess.JobModeBackground,
		StartedAt: time.Now(),
	}
	mgr.Processes.HandleCommandRefusal(ctx, notice)
	if pending := mgr.Coordinator.Guidance.PendingIDs(ctx, sess.ID); len(pending) != 0 {
		t.Fatalf("stopped session queued refusal guidance: %v", pending)
	}

	// Person resumes the session; the unshown refusal is now queued.
	loop.Waits.InterruptSleep(ctx, sess.ID)
	mgr.Processes.HandleCommandRefusal(ctx, notice)
	if pending := mgr.Coordinator.Guidance.PendingIDs(ctx, sess.ID); len(pending) != 1 {
		t.Fatalf("resumed session pending guidance = %v, want 1", pending)
	}
}

// TestHandleCommandRefusalWaitEndingInBetweenQueuesRefusal verifies that if a
// wait ends before NudgeProcessRefused claims it, HandleCommandRefusal does not
// falsely count it as taken by the wait and instead queues it for the next turn.
func TestHandleCommandRefusalWaitEndingInBetweenQueuesRefusal(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(bg)
	handle, lease, _ := startRefusalProgram(t, bg, sess.ID)
	lease.setRefusals(refusalObservation().Refusals)

	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	loop.Waits.EnterSleep(ctx, sess.ID, time.Time{}, "waiting for command",
		[]loopwake.WaitTrigger{loopwake.WaitTriggerProcessDone}, []string{handle},
		loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
	// Wait ends just before the refusal reaches NudgeProcessRefused.
	loop.Waits.InterruptSleep(ctx, sess.ID)

	notice := bgprocess.RefusalNotice{
		SessionID: sess.ID, Handle: handle, OriginTool: "command", Mode: bgprocess.JobModeBackground,
		StartedAt: time.Now(),
	}
	mgr.Processes.HandleCommandRefusal(ctx, notice)
	if pending := mgr.Coordinator.Guidance.PendingIDs(ctx, sess.ID); len(pending) != 1 {
		t.Fatalf("pending guidance after wait ended = %v, want 1", pending)
	}
	testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(ctx, sess.ID, nil))
	msgs, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get transcript", err)
	found := false
	for _, m := range msgs {
		if strings.Contains(m.Content, "sandbox_refusals:") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("queued refusal after wait ended was not delivered; transcript=%+v", msgs)
	}
}

type testStageLease struct {
	mu        sync.Mutex
	refusals  confine.SandboxRefusals
	listeners []func()
}

func (l *testStageLease) Refusals() confine.SandboxRefusals {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.refusals
	if out.Witness == "" {
		out.Witness = confine.WitnessKernel
	}
	out.Refusals = append([]confine.SandboxRefusal(nil), l.refusals.Refusals...)
	return out
}

func (*testStageLease) LineageID() string                   { return "" }
func (*testStageLease) ObservedHosts() []confine.EgressHost { return nil }
func (*testStageLease) HostsOmitted() int                   { return 0 }

func (l *testStageLease) OnRefusal(fn func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.listeners = append(l.listeners, fn)
}

func (l *testStageLease) setRefusals(refusals confine.SandboxRefusals) {
	l.mu.Lock()
	l.refusals = refusals
	l.refusals.Refusals = append([]confine.SandboxRefusal(nil), refusals.Refusals...)
	l.mu.Unlock()
}

func (l *testStageLease) refuse(operation, target string, recovery confine.RefusalRecovery) {
	l.mu.Lock()
	l.refusals.Refusals = append(l.refusals.Refusals, confine.SandboxRefusal{Operation: operation, Target: target, Count: 1, Recovery: recovery})
	listeners := append([]func(){}, l.listeners...)
	l.mu.Unlock()
	for _, fn := range listeners {
		fn()
	}
}

func startRefusalProgram(t *testing.T, bg *bgprocess.Registry, sessionID string) (handle string, lease *testStageLease, finish func()) {
	t.Helper()
	release := make(chan struct{})
	handle, err := bg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID,
		CommandLine: "vm start", OriginTool: "command", ToolCallID: "call-1",
		Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			select {
			case <-release:
				return bgprocess.ProgramJobResult{}, nil
			case <-ctx.Done():
				return bgprocess.ProgramJobResult{ExitCode: 130}, ctx.Err()
			}
		},
	})
	testutil.FailErr(t, "start program", err)
	var once sync.Once
	finish = func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	lease = &testStageLease{}
	bg.AttachProgramStage(t.Context(), sessionID, handle, bgprocess.ProgramStage{
		Boundary: confine.Boundary{Applied: true}, Lease: lease,
	})
	return handle, lease, finish
}

func TestQueuedRefusalClearedBeforeDeliveryIsToldAtCommandEnd(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var offers, completed atomic.Int32
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Runs: mgr.Processes.Runs,
		Refused: func(rctx context.Context, notice bgprocess.RefusalNotice) {
			mgr.Processes.HandleCommandRefusal(rctx, notice)
			offers.Add(1)
		},
		Complete: func(cctx context.Context, completion bgprocess.Completion) {
			mgr.Processes.HandleCommandCompletion(cctx, completion)
			completed.Add(1)
		},
	})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	mgr.SetBackgroundRegistry(bg)

	handle, lease, _ := startRefusalProgram(t, bg, sess.ID)
	lease.refuse("network-bind", "/tmp/cleared.sock", confine.RecoverHostExecution)
	testutil.WaitFor(t, "refusal queued", func() bool { return offers.Load() >= 1 })
	if got := bg.Output.UnshownRefusals(sess.ID, handle); got != 1 {
		t.Fatalf("unshown before delivery = %d, want 1", got)
	}

	// Clearing the queue drops the undelivered notice without advancing the watermark.
	mgr.Coordinator.Runtime.Kicks().ClearPending(sess.ID)
	_, stopErr := bg.Lifecycle.Stop(sess.ID, handle, bgprocess.TerminationStoppedByAgent)
	testutil.FailErr(t, "stop program", stopErr)
	testutil.WaitFor(t, "completion handled", func() bool { return completed.Load() >= 1 })

	testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(ctx, sess.ID, nil))
	msgs, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get transcript", err)
	for _, m := range msgs {
		if strings.Contains(m.Content, "/tmp/cleared.sock") && strings.Contains(m.Content, "termination=stopped_by_agent") {
			return
		}
	}
	t.Fatalf("cleared refusal was not delivered on command end; transcript=%+v", msgs)
}

func TestTwoRefusalsBeforeQueueDeliveryAreBothToldOnce(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var offers atomic.Int32
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Refused: func(rctx context.Context, notice bgprocess.RefusalNotice) {
			mgr.Processes.HandleCommandRefusal(rctx, notice)
			offers.Add(1)
		},
	})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(bg)

	handle, lease, _ := startRefusalProgram(t, bg, sess.ID)
	lease.refuse("network-bind", "/tmp/first.sock", confine.RecoverHostExecution)
	testutil.WaitFor(t, "first refusal offered", func() bool { return offers.Load() >= 1 })

	// Second refusal arrives between offer and delivery: both are told once.
	lease.refuse("file-write-create", "/outside/second.txt", confine.RecoverWriteRoot)
	testutil.WaitFor(t, "second refusal offered", func() bool { return offers.Load() >= 2 })

	testutil.FailErr(t, "DeliverPending first", mgr.Coordinator.Guidance.DeliverPending(ctx, sess.ID, nil))
	if got := bg.Output.UnshownRefusals(sess.ID, handle); got != 0 {
		t.Fatalf("unshown after delivering both = %d, want 0", got)
	}
	msgs, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get transcript", err)
	var refusalMsg string
	for _, m := range msgs {
		if strings.Contains(m.Content, "sandbox_refusals:") {
			refusalMsg = m.Content
			break
		}
	}
	for _, want := range []string{"/tmp/first.sock", "/outside/second.txt", "unshown_refusals=2"} {
		if !strings.Contains(refusalMsg, want) {
			t.Fatalf("delivered refusal missing %q: %s", want, refusalMsg)
		}
	}

	// A third refusal later reports only 1 unshown refusal (not repeating the first two).
	lease.refuse("file-write-create", "/outside/third.txt", confine.RecoverWriteRoot)
	testutil.WaitFor(t, "third refusal offered", func() bool { return offers.Load() >= 3 })
	testutil.FailErr(t, "DeliverPending second", mgr.Coordinator.Guidance.DeliverPending(ctx, sess.ID, nil))
	msgs, err = sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get transcript after third", err)
	last := msgs[len(msgs)-1].Content
	if !strings.Contains(last, "/outside/third.txt") || !strings.Contains(last, "unshown_refusals=1") {
		t.Fatalf("third refusal repeated prior unshown count: %s", last)
	}
}

func TestRefusalWhileFirstIsStagedIsImmediatelyOfferedOnAck(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	var offers atomic.Int32
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Refused: func(rctx context.Context, notice bgprocess.RefusalNotice) {
			mgr.Processes.HandleCommandRefusal(rctx, notice)
			offers.Add(1)
		},
	})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	mgr.SetBackgroundRegistry(bg)

	handle, lease, _ := startRefusalProgram(t, bg, sess.ID)
	lease.refuse("network-bind", "/tmp/first.sock", confine.RecoverHostExecution)
	testutil.WaitFor(t, "first refusal offered", func() bool { return offers.Load() >= 1 })

	// Stage and render the first refusal (containing only refusal #1).
	kicks := mgr.Coordinator.Runtime.Kicks()
	if staged := kicks.TakePendingKickIDUnless(sess.ID, nil); staged == "" {
		t.Fatal("expected first refusal kick to stage")
	}
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	testutil.FailErr(t, "NewReader", err)
	rendered, kickLease, ok, err := kicks.RenderPendingNudge(ctx, sess.ID, kick.CoordinatorKickRenderContext{Reader: reader})
	testutil.FailErr(t, "RenderPendingNudge", err)
	if !ok || !strings.Contains(rendered, "/tmp/first.sock") || strings.Contains(rendered, "/outside/second.txt") {
		t.Fatalf("first staged render = %q (ok=%v)", rendered, ok)
	}

	// Second refusal arrives while the first is staged; no third refusal and no command end occur.
	lease.refuse("file-write-create", "/outside/second.txt", confine.RecoverWriteRoot)
	testutil.WaitFor(t, "second refusal offered while staged", func() bool { return offers.Load() >= 2 })

	// Acking the first delivery advances watermark to 1 and immediately offers the remainder.
	kicks.AckPendingNudge(sess.ID, kickLease)
	if got := bg.Output.UnshownRefusals(sess.ID, handle); got != 1 {
		t.Fatalf("unshown right after ack of first = %d, want 1", got)
	}
	if pending := mgr.Coordinator.Guidance.PendingIDs(ctx, sess.ID); len(pending) != 1 {
		t.Fatalf("remainder was not immediately queued on ack: pending=%v", pending)
	}

	testutil.FailErr(t, "DeliverPending remainder", mgr.Coordinator.Guidance.DeliverPending(ctx, sess.ID, nil))
	if got := bg.Output.UnshownRefusals(sess.ID, handle); got != 0 {
		t.Fatalf("unshown after delivering remainder = %d, want 0", got)
	}
	msgs, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get transcript", err)
	var delivered string
	for _, m := range msgs {
		if strings.Contains(m.Content, "/outside/second.txt") {
			delivered = m.Content
			break
		}
	}
	if !strings.Contains(delivered, "unshown_refusals=1") {
		t.Fatalf("remainder delivery missing unshown_refusals=1: %s", delivered)
	}
}

func TestRefusalBetweenSelectOrParkAndEnterSleepWakesWorkerOnceAndKeepsWatch(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "refusal-select-or-park.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(database)
	mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

	parent, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	worker, err := st.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker session", err)

	waitStore := &awaitstore.Store{DB: database}
	watches := watch.NewStore(database, nil, watch.ProjectRootAuthority(database))
	mgr.Processes.SetWatches(watches)

	completed := make(chan bgprocess.Completion, 1)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(cctx context.Context, c bgprocess.Completion) {
			mgr.Processes.HandleCommandCompletion(cctx, c)
			completed <- c
		},
	})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	mgr.SetBackgroundRegistry(bg)

	loop := mgr.Coordinator.Runtime.CoordinatorLoop()
	loop.Subscriptions.SetWaitStore(waitStore)
	loop.Subscriptions.SetWatchStore(watches)

	handle, lease, _ := startRefusalProgram(t, bg, worker.ID)
	const workerJobID = "worker-job-refusal-race"
	_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', 'running', 'test', 'test', '2026-01-01T00:00:00Z')`,
		workerJobID, testdbseed.DefaultProjectID, parent.ID, worker.ID)
	testutil.FailErr(t, "seed worker job", err)
	owner := watch.ScopeOwner(testdbseed.DefaultProjectID, worker.ID, workerJobID)
	reg, err := watches.Register(ctx, watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{handle}}},
	})
	testutil.FailErr(t, "register command watch", err)

	// 1. SelectOrPark stores the durable wait lease before enterSleep registers it.
	sel, err := watches.SelectOrPark(ctx, watch.SelectRequest{
		Owner:     owner,
		Handles:   []string{reg.Handle},
		AllowPark: true,
		ParkLease: awaitstore.Lease{
			SessionID:     worker.ID,
			RootSessionID: parent.ID,
			ProjectID:     testdbseed.DefaultProjectID,
			ToolCallID:    "wait-call-1",
			WorkerJobID:   workerJobID,
			Deadline:      time.Now().Add(time.Hour),
			Conditions:    []awaitstore.Condition{{Kind: watch.ConditionWatchMatch, Handles: []string{reg.Handle}}},
			Reason:        "waiting for watched command",
		},
	})
	testutil.FailErr(t, "SelectOrPark", err)
	if !sel.Parked || sel.Lease.ID == "" {
		t.Fatalf("SelectOrPark = %+v, want parked lease", sel)
	}

	// 2. Refusal arrives between storing the wait and registering enterSleep.
	lease.refuse("network-bind", "/tmp/between-park-and-sleep.sock", confine.RecoverHostExecution)
	mgr.Processes.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
		SessionID:  worker.ID,
		Handle:     handle,
		OriginTool: "command",
		Mode:       bgprocess.JobModeBackground,
		StartedAt:  time.Now(),
		Stages:     []hostcmd.StageResult{{Command: "sleep 30"}},
	})
	if pending := mgr.Coordinator.Guidance.PendingIDs(ctx, worker.ID); len(pending) != 1 {
		t.Fatalf("expected refusal before enterSleep to queue guidance, got %v", pending)
	}
	if _, active, err := waitStore.ForSession(ctx, worker.ID); err != nil || !active {
		t.Fatalf("expected lease to remain active before enterSleep, active=%v err=%v", active, err)
	}

	// 3. Registering the sleep checks RefusalObservation once and wakes the worker exactly once.
	testutil.FailErr(t, "RecoverWaitLeases registers sleep", loopwake.RecoverWaitLeases(ctx, loop.Subscriptions, waitStore))
	if _, active, err := waitStore.ForSession(ctx, worker.ID); err != nil || active {
		t.Fatalf("expected lease to settle on unshown refusal, active=%v err=%v", active, err)
	}
	resumedLeaseID, winner, ok, err := waitStore.PendingWorkerResume(ctx, workerJobID)
	testutil.FailErr(t, "PendingWorkerResume", err)
	if !ok || resumedLeaseID != sel.Lease.ID {
		t.Fatalf("PendingWorkerResume = (%q, %+v, %v), want lease %q", resumedLeaseID, winner, ok, sel.Lease.ID)
	}
	if winner.Outcome != awaitstore.OutcomeRefused || !strings.Contains(winner.Report, "/tmp/between-park-and-sleep.sock") {
		t.Fatalf("settled winner = %+v, want refused with report", winner)
	}
	if got := bg.Output.UnshownRefusals(worker.ID, handle); got != 0 {
		t.Fatalf("unshown refusals after wake = %d, want 0", got)
	}
	routedCount := 0
	for _, rec := range loop.Outcomes.For(worker.ID).Wakes.Snapshot() {
		if rec.State == api.WakeStateRoutedToWait {
			routedCount++
		}
	}
	if routedCount != 1 {
		t.Fatalf("routed wait wakes = %d, want exactly 1", routedCount)
	}

	// Queued guidance from step 2 is suppressed because the wait already delivered the refusal.
	testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(ctx, worker.ID, nil))
	msgs, err := st.Transcript.GetMessages(ctx, worker.ID)
	testutil.FailErr(t, "get worker transcript", err)
	for _, m := range msgs {
		if strings.Contains(m.Content, "/tmp/between-park-and-sleep.sock") {
			t.Fatalf("duplicate queued refusal delivered after wait wake: %s", m.Content)
		}
	}

	// 4. The watch for the command's end continues and matches when the command exits.
	_, err = bg.Lifecycle.Stop(worker.ID, handle, bgprocess.TerminationStoppedByAgent)
	testutil.FailErr(t, "stop watched command", err)
	select {
	case <-completed:
	case <-ctx.Done():
		t.Fatal("command completion did not fire")
	}
	selEnd, err := watches.SelectOrPark(ctx, watch.SelectRequest{
		Owner:     owner,
		Handles:   []string{reg.Handle},
		AllowPark: false,
	})
	testutil.FailErr(t, "SelectOrPark after command exit", err)
	if selEnd.Parked || selEnd.Winner.Kind != watch.ConditionWatchMatch {
		t.Fatalf("watch did not continue to match command end: %+v", selEnd)
	}
}

func TestPlainProcessWaitWakesOnceWhenRefusalArrivedBeforeWait(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(handle string) map[string]any
	}{
		{
			name: "explicit_handle",
			args: func(handle string) map[string]any {
				return map[string]any{
					"conditions": []any{map[string]any{"kind": "process_done", "handles": []any{handle}}},
					"timeout_ms": 60000,
				}
			},
		},
		{
			name: "wildcard_process_done",
			args: func(string) map[string]any {
				return map[string]any{
					"conditions": []any{map[string]any{"kind": "process_done"}},
					"timeout_ms": 60000,
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			database := testdbfixture.Open(t, "plain-wait-refusal-"+tc.name+".db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			st := store.NewSQL(database)
			mgr := NewHost(st, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
			mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			waitStore := &awaitstore.Store{DB: database}
			bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
			t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
			mgr.SetBackgroundRegistry(bg)

			var mu sync.Mutex
			var deliveries []awaitstore.Condition
			loop := mgr.Coordinator.Runtime.CoordinatorLoop()
			deps := mgr.Coordinator.Loop.Build()
			deps.RunWaitResume = func(_ context.Context, _ string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				mu.Lock()
				deliveries = append(deliveries, delivery.Condition)
				mu.Unlock()
				return &promptresult.Result{}, nil
			}
			loop.SetDeps(deps)

			reg := tools.NewDefaultRegistry()
			testutil.FailErr(t, "register wait tool", loopwake.RegisterWaitTool(reg, loop.Subscriptions, loopwake.WaitToolDeps{
				Store:          waitStore,
				RuntimeContext: ctx,
				WorkerKnown:    func(context.Context, string, string) (bool, error) { return true, nil },
			}))

			handle, lease, _ := startRefusalProgram(t, bg, sess.ID)
			lease.refuse("network-bind", "/tmp/plain-wait-race.sock", confine.RecoverHostExecution)
			mgr.Processes.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
				SessionID:  sess.ID,
				Handle:     handle,
				OriginTool: "command",
				Mode:       bgprocess.JobModeBackground,
				StartedAt:  time.Now(),
				Stages:     []hostcmd.StageResult{{Command: "sleep 30"}},
			})

			tctx := tools.ToolContext{
				Identity: tools.InvocationIdentity{
					SessionID:  sess.ID,
					ProjectID:  testdbseed.DefaultProjectID,
					ToolCallID: "plain-wait-call",
				},
			}
			_, err = reg.Run(ctx, "wait", tc.args(handle), tctx)
			testutil.FailErr(t, "run wait tool", err)

			testutil.WaitFor(t, "plain wait resumed on pre-existing refusal", func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(deliveries) == 1
			})
			loop.Turns.WaitForAsyncTurns(ctx)

			mu.Lock()
			got := append([]awaitstore.Condition(nil), deliveries...)
			mu.Unlock()
			if len(got) != 1 || got[0].Outcome != awaitstore.OutcomeRefused || !strings.Contains(got[0].Report, "/tmp/plain-wait-race.sock") {
				t.Fatalf("deliveries = %+v, want 1 refused delivery with report", got)
			}
			if gotUnshown := bg.Output.UnshownRefusals(sess.ID, handle); gotUnshown != 0 {
				t.Fatalf("unshown refusals after plain wait wake = %d, want 0", gotUnshown)
			}
			testutil.FailErr(t, "DeliverPending", mgr.Coordinator.Guidance.DeliverPending(ctx, sess.ID, nil))
			msgs, err := st.Transcript.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "get transcript", err)
			for _, m := range msgs {
				if strings.Contains(m.Content, "/tmp/plain-wait-race.sock") {
					t.Fatalf("duplicate queued refusal delivered after plain wait wake: %s", m.Content)
				}
			}
		})
	}
}
