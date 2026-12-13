package promptloop

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/terminal"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func heldTestLoop(held *heldcall.Registry) *PromptLoop {
	return NewPromptLoopForTest(PromptLoopDeps{
		Tools: ToolsDeps{
			HeldCalls:      held,
			HeldCallBudget: 20 * time.Millisecond,
		},
	})
}

func heldTestCall(run func(context.Context) toolInvocation) heldToolCall {
	return heldToolCall{
		contract:   toolcontract.Contract{DetachAfterBudget: true},
		argsDigest: "digest",
		run:        run,
	}
}

func runHeldTestCall(loop *PromptLoop, call heldToolCall) toolInvocation {
	return loop.Batch.runHeldToolCall(
		context.Background(),
		&api.Session{ID: "s1", ProjectID: "p1"},
		api.ToolCall{ID: "tc1", Name: "find"},
		tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "s1"},
		},
		call,
	)
}

func heldTestRegistry(t *testing.T) (*heldcall.Registry, <-chan string) {
	t.Helper()
	settled := make(chan string, 1)
	held := heldcall.New(nil, func(_, handle string) { settled <- handle })
	t.Cleanup(func() { testutil.FailErr(t, "close held calls", held.Close(context.WithoutCancel(t.Context()))) })
	return held, settled
}

func heldHandoffResult(t *testing.T, run toolInvocation) heldcall.Result {
	t.Helper()
	var result heldcall.Result
	testutil.FailErr(t, "decode held result", json.Unmarshal([]byte(run.content), &result))
	if !result.Running || result.Handle == "" || result.Tool != "find" {
		t.Fatalf("held result = %+v", result)
	}
	return result
}

func settledHeldResult(t *testing.T, held *heldcall.Registry, settled <-chan string, handle string) *heldcall.Settled {
	t.Helper()
	if got := testutil.Receive(t, "held call settles", settled); got != handle {
		t.Fatalf("settled handle = %q, want %q", got, handle)
	}
	status, err := held.Status("s1", handle)
	testutil.FailErr(t, "read settled held call", err)
	if status.Settled == nil {
		t.Fatalf("held call %q has no settled result: %+v", handle, status)
	}
	return status.Settled
}

func TestDetachableCallOutlivingItsBudgetReturnsAHandleAndKeepsRunning(t *testing.T) {
	held, settled := heldTestRegistry(t)
	release := make(chan struct{})
	releaseCall := sync.OnceFunc(func() { close(release) })
	defer releaseCall()
	call := heldTestCall(func(ctx context.Context) toolInvocation {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return toolInvocation{content: `{"results":["a.rs"]}`, invoked: true}
	})

	run := runHeldTestCall(heldTestLoop(held), call)

	result := heldHandoffResult(t, run)
	if run.captures.process == nil || !run.captures.process.Running || run.captures.process.Handle != result.Handle || run.captures.ownerRef != result.Handle {
		t.Fatalf("held call did not carry its handle on the result: %+v", run.captures)
	}
	if !run.invoked || !run.succeeded() {
		t.Fatalf("a handoff is a completed call: invoked=%t succeeded=%t", run.invoked, run.succeeded())
	}
	if known, running := held.State("s1", result.Handle); !known || !running {
		t.Fatalf("held state = known:%t running:%t", known, running)
	}

	releaseCall()
	final := settledHeldResult(t, held, settled, result.Handle)
	if final.Content != `{"results":["a.rs"]}` {
		t.Fatalf("settled content = %q", final.Content)
	}
}

func TestDetachableCallInsideItsBudgetReturnsItsOwnResult(t *testing.T) {
	held := heldcall.New(nil, nil)
	call := heldTestCall(func(context.Context) toolInvocation {
		return toolInvocation{content: "listing", invoked: true}
	})

	run := runHeldTestCall(heldTestLoop(held), call)

	if run.content != "listing" || run.captures.process != nil {
		t.Fatalf("inline result = %+v", run)
	}
	if held.HasHandles("s1") {
		t.Fatal("an inline call left a handle behind")
	}
}

func TestHeldCallSettlesWithTheOutcomeOfItsOwnResult(t *testing.T) {
	held, settled := heldTestRegistry(t)
	release := make(chan struct{})
	releaseCall := sync.OnceFunc(func() { close(release) })
	defer releaseCall()
	call := heldTestCall(func(context.Context) toolInvocation {
		<-release
		return toolInvocation{
			content: "Rejected: SURVEY_GLOB_INVALID",
			facts:   guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeRejected}.WithCode("SURVEY_GLOB_INVALID"),
		}
	})
	result := heldHandoffResult(t, runHeldTestCall(heldTestLoop(held), call))
	releaseCall()

	final := settledHeldResult(t, held, settled, result.Handle)
	if final.Outcome != api.ToolResultOutcomeRejected || len(final.Facts.Codes) != 1 || final.Facts.Codes[0] != "SURVEY_GLOB_INVALID" {
		t.Fatalf("settled = %+v, want the rejection and its code", final)
	}
}

// TestRecallOutputInvocationSettlementAndRecoveryA7 drives the same recall
// output invocation through production promptloop dispatch (Begin), settlement
// (Settle), and session/execution recovery (ReconcileToolResults /
// RecoverSettledToolResults) when transcript persistence was missed, verifying
// the recovered Completed result and unchanged reader effects (one dispatch,
// one refusal/exit claim, one PTY cursor consumption).
func TestRecallOutputInvocationSettlementAndRecoveryA7(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "promptloop-recovery-a7.db"))
	sessionID := "a7-prod-recovery"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	st := store.NewSQL(sqlDB)
	recorder := invocation.NewSQLRecorder(sqlDB)
	ts := transcript.New(st.Sessions, st.Transcript, st.Turns, nil, nil)
	recovery := execution.NewRecovery(st.Sessions, st.Turns, ts, nil, nil)
	recovery.SetRecorder(recorder)

	var obsMu sync.Mutex
	exitObs := map[string]*bgprocess.ExitObservation{}
	completedCh := make(chan string, 4)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Completed: func(_ context.Context, comp bgprocess.Completion) {
			obsMu.Lock()
			exitObs[comp.Handle] = comp.ExitObservation
			obsMu.Unlock()
			completedCh <- comp.Handle
		},
	})
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })

	var jobDispatches, ptyDispatches atomic.Int32
	cmdOut := &command.CommandOutputTool{Registry: bg}
	ptyRead := terminal.ReadHandler(bg)

	svc := recall.NewService(sqlDB, dir)
	svc.SetRecordAuthorizer(native.TurnReachRecordAuthorizer(svc.RecordRegistry()))
	svc.SetRecordOperationGate(func(context.Context, recall.Caller, string, string, map[string]any) error { return nil })
	testutil.FailErr(t, "BindRecallDomainViews", native.BindRecallDomainViews(svc, native.DomainViewBindings{
		JobOutput: func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			jobDispatches.Add(1)
			return cmdOut.Run(c, a, tc)
		},
		TerminalOutput: func(c context.Context, a map[string]any, tc tools.ToolContext) (string, error) {
			ptyDispatches.Add(1)
			return ptyRead(c, a, tc)
		},
	}))

	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterRecallTool", native.RegisterRecallTool(reg, svc))
	testutil.FailErr(t, "RegisterTerminalSessionTools", native.RegisterTerminalSessionTools(reg, bg))

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{Tools: reg},
		Tools:   ToolsDeps{Invocations: recorder},
	})
	sess := &api.Session{
		ID: sessionID, ProjectID: testdbseed.DefaultProjectID,
		Mode: api.SessionModeAgent, Posture: api.SessionPostureBuild,
	}
	offered := []string{"recall", "command_output", "terminal_read", terminal.OpenToolName, terminal.CloseToolName}
	plan := toolsurface.Compile(offered, nil)
	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Turn:     tools.InvocationTurn{TurnOfferedToolNames: offered, TurnToolPlan: plan},
	}

	t.Run("job_output", func(t *testing.T) {
		runJobOutputSettlementRecoveryA7(t, ctx, bg, st, loop, recovery, sess, sessionID, baseTC, completedCh, &obsMu, exitObs, &jobDispatches)
	})
	t.Run("terminal_output", func(t *testing.T) {
		runTerminalOutputSettlementRecoveryA7(t, ctx, dir, reg, ptyRead, st, loop, recovery, sess, sessionID, baseTC, &ptyDispatches)
	})
}

func runJobOutputSettlementRecoveryA7(
	t *testing.T,
	ctx context.Context,
	bg *bgprocess.Registry,
	st *store.Repositories,
	loop *PromptLoop,
	recovery *execution.Recovery,
	sess *api.Session,
	sessionID string,
	baseTC tools.ToolContext,
	completedCh <-chan string,
	obsMu *sync.Mutex,
	exitObs map[string]*bgprocess.ExitObservation,
	jobDispatches *atomic.Int32,
) {
	t.Helper()
	hJob, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID,
		CommandLine: "prod-recovery-job", OriginTool: "command", ToolCallID: "orig-job",
		Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(stdout, "job-recovery-body\n")
			return bgprocess.ProgramJobResult{
				ExitCode: 0,
				Observation: &confine.Observation{
					Boundary: confine.Boundary{Applied: true},
					Refusals: confine.SandboxRefusals{
						Witness:  confine.WitnessKernel,
						Refusals: []confine.SandboxRefusal{{Operation: "network-bind", Target: "/tmp/rec.sock", Count: 1, Recovery: confine.RecoverHostExecution}},
					},
				},
			}, nil
		},
	})
	testutil.FailErr(t, "StartProgram", err)
	select {
	case got := <-completedCh:
		if got != hJob {
			t.Fatalf("completed handle = %q, want %q", got, hJob)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for job completion")
	}
	obsMu.Lock()
	obs := exitObs[hJob]
	obsMu.Unlock()
	if bg.Output.UnshownRefusals(sessionID, hJob) != 1 || obs == nil || obs.Observed() {
		t.Fatalf("expected pending refusal & unclaimed exit before dispatch: unshown=%d observed=%v", bg.Output.UnshownRefusals(sessionID, hJob), obs.Observed())
	}

	args := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hJob, "cursor": "0"}}}
	testutil.FailErr(t, "append assistant job call", st.Transcript.AppendMessages(ctx, sessionID, api.Message{
		ID: "asst-job-rec", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-job-rec", Name: "recall", Args: args}},
	}))
	run := loop.Tools.executeToolCall(ctx, sess, sessionID, "recall job.output", nil,
		api.ToolCall{ID: "call-job-rec", Name: "recall", Args: args}, baseTC, nil, 0, "asst-job-rec", api.CoordinatorRunContext{})
	if !run.invoked || run.receipt == nil {
		t.Fatalf("expected invoked recall job.output with receipt, got invoked=%v receipt=%+v content=%q", run.invoked, run.receipt, run.content)
	}
	settled, err := loop.Tools.settleInvocation(ctx, run, api.InvocationStatusCompleted, string(run.contract.Evidence()), "msg-job-rec", hJob)
	testutil.FailErr(t, "settleInvocation job.output", err)

	// Recover twice without appending the original tool row.
	testutil.FailErr(t, "ReconcileToolResults 1", recovery.ReconcileToolResults(ctx, sessionID))
	testutil.FailErr(t, "RecoverSettledToolResults 2", recovery.RecoverSettledToolResults(ctx))

	msgs, err := st.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "GetMessages", err)
	assertRecoveredCompletedRecall(t, msgs, "call-job-rec", "asst-job-rec", settled.receipt.ID, hJob)
	if jobDispatches.Load() != 1 || bg.Output.UnshownRefusals(sessionID, hJob) != 0 || !obs.Observed() {
		t.Fatalf("recovery altered job reader effects: dispatches=%d unshown=%d observed=%v", jobDispatches.Load(), bg.Output.UnshownRefusals(sessionID, hJob), obs.Observed())
	}
}

func runTerminalOutputSettlementRecoveryA7(
	t *testing.T,
	ctx context.Context,
	dir string,
	reg *tools.DefaultRegistry,
	ptyRead tools.ToolHandler,
	st *store.Repositories,
	loop *PromptLoop,
	recovery *execution.Recovery,
	sess *api.Session,
	sessionID string,
	baseTC tools.ToolContext,
	ptyDispatches *atomic.Int32,
) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	script := filepath.Join(dir, "pty_recovery_a7.sh")
	testutil.FailErr(t, "write pty script", os.WriteFile(script, []byte("#!/bin/sh\nprintf 'PTY_RECOVERY_LINE\\n'\n"), 0o755))
	rawOpen, err := reg.Run(ctx, terminal.OpenToolName, map[string]any{"command": script}, baseTC)
	testutil.FailErr(t, "terminal_open", err)
	var opened terminal.OpenResult
	testutil.FailErr(t, "decode terminal_open", json.Unmarshal([]byte(rawOpen), &opened))
	defer func() { _, _ = reg.Run(ctx, terminal.CloseToolName, map[string]any{"id": opened.ID}, baseTC) }()

	args := map[string]any{"record": map[string]any{"view": "terminal.output", "params": map[string]any{"id": opened.ID, "idle_ms": 100, "timeout_ms": 2000}}}
	testutil.FailErr(t, "append assistant pty call", st.Transcript.AppendMessages(ctx, sessionID, api.Message{
		ID: "asst-pty-rec", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-pty-rec", Name: "recall", Args: args}},
	}))
	run := loop.Tools.executeToolCall(ctx, sess, sessionID, "recall terminal.output", nil,
		api.ToolCall{ID: "call-pty-rec", Name: "recall", Args: args}, baseTC, nil, 0, "asst-pty-rec", api.CoordinatorRunContext{})
	if !run.invoked || run.receipt == nil {
		t.Fatalf("expected invoked recall terminal.output with receipt, got invoked=%v receipt=%+v content=%q", run.invoked, run.receipt, run.content)
	}
	var wrap recall.Result
	testutil.FailErr(t, "decode recall pty result", json.Unmarshal([]byte(run.content), &wrap))
	payload, err := json.Marshal(wrap.Record.Data)
	testutil.FailErr(t, "marshal pty data", err)
	var firstRead terminal.TerminalReadResult
	testutil.FailErr(t, "unmarshal pty read", json.Unmarshal(payload, &firstRead))
	if firstRead.StartCursor != 0 || firstRead.NextCursor == 0 || !strings.Contains(firstRead.Text, "PTY_RECOVERY_LINE") {
		t.Fatalf("unexpected initial PTY read: %+v", firstRead)
	}
	settled, err := loop.Tools.settleInvocation(ctx, run, api.InvocationStatusCompleted, string(run.contract.Evidence()), "msg-pty-rec", opened.ID)
	testutil.FailErr(t, "settleInvocation terminal.output", err)

	// Recover twice without appending the original tool row.
	testutil.FailErr(t, "ReconcileToolResults pty 1", recovery.ReconcileToolResults(ctx, sessionID))
	testutil.FailErr(t, "RecoverSettledToolResults pty 2", recovery.RecoverSettledToolResults(ctx))

	msgs, err := st.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "GetMessages pty", err)
	assertRecoveredCompletedRecall(t, msgs, "call-pty-rec", "asst-pty-rec", settled.receipt.ID, opened.ID)
	if ptyDispatches.Load() != 1 {
		t.Fatalf("recovery redispatched terminal.output: dispatches=%d, want 1", ptyDispatches.Load())
	}
	// Follow-up direct read confirms cursor stayed at firstRead.NextCursor (no double consumption).
	rawFollow, err := ptyRead(ctx, map[string]any{"id": opened.ID, "idle_ms": 50, "timeout_ms": 500}, baseTC)
	testutil.FailErr(t, "follow-up ptyRead", err)
	var follow terminal.TerminalReadResult
	testutil.FailErr(t, "decode follow-up ptyRead", json.Unmarshal([]byte(rawFollow), &follow))
	if follow.StartCursor != firstRead.NextCursor || follow.BytesReturned != 0 {
		t.Fatalf("PTY cursor shifted during recovery: start=%d want=%d bytes=%d", follow.StartCursor, firstRead.NextCursor, follow.BytesReturned)
	}
}

func assertRecoveredCompletedRecall(t *testing.T, msgs []api.Message, toolCallID, assistantMsgID, receiptID, ownerRef string) {
	t.Helper()
	found := 0
	for _, msg := range msgs {
		res := msg.ToolResult
		if res == nil || res.ToolCallID != toolCallID {
			continue
		}
		found++
		if res.Tool != "recall" || res.AssistantMessageID != assistantMsgID {
			t.Fatalf("recovered result identity mismatch: %+v", res)
		}
		if res.Outcome != api.ToolResultOutcomeCompleted {
			t.Fatalf("recovered outcome = %q, want %q (content=%q)", res.Outcome, api.ToolResultOutcomeCompleted, res.Content)
		}
		if res.Invocation == nil || res.Invocation.ID != receiptID || res.Invocation.Status != api.InvocationStatusCompleted || !res.Invocation.Invoked || res.Invocation.Evidence.OwnerRef != ownerRef {
			t.Fatalf("recovered invocation receipt mismatch: %+v", res.Invocation)
		}
	}
	if found != 1 {
		t.Fatalf("recovered tool rows for %q = %d, want 1", toolCallID, found)
	}
}
