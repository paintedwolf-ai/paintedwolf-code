package promptloop

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
// output invocation through production promptloop dispatch (Begin), production
// batch settlement (settleToolResult), and session/execution recovery
// (ReconcileToolResults / RecoverSettledToolResults). It verifies what is
// actually durable in invocation_receipts today (one dispatch, one claim/cursor
// consumption, completed receipt persisted without global recovery widening)
// and verifies that a settled rejection recovers by invocation identity once
// without re-dispatch.
func TestRecallOutputInvocationSettlementAndRecoveryA7(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, filepath.Join(dir, "promptloop-recovery-a7.db"))
	sessionID := "a7-prod-recovery"
	testdbseed.InsertSessionWithRoot(t, sqlDB, sessionID, testdbseed.DefaultProjectID, dir)

	st := store.NewSQL(sqlDB)
	recorder := invocation.NewSQLRecorder(sqlDB)
	outcomes := invocation.NewOutcomeStore(sqlDB, dir)
	freshOutcomes := invocation.NewOutcomeStore(sqlDB, dir)
	freshRecorder := invocation.NewSQLRecorder(sqlDB)
	ts := transcript.New(st.Sessions, st.Transcript, st.Turns, st.People, nil)
	recovery := execution.NewRecovery(st.Sessions, st.Turns, ts, execution.NewStatus(st.Sessions, st.Transcript), nil)
	recovery.SetRecorder(freshRecorder)
	recovery.SetOutcomeStore(freshOutcomes)
	recovery.SetOutcomeAuthorizer(func(_ context.Context, tuple invocation.OutcomeTuple) error {
		if tuple.SessionID != sessionID || tuple.ProjectID != testdbseed.DefaultProjectID {
			return invocation.ErrOutcomeUnauthorized
		}
		return nil
	})

	var obsMu sync.Mutex
	exitObs := map[string]*bgprocess.ExitObservation{}
	completedCh := make(chan string, 4)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(_ context.Context, comp bgprocess.Completion) {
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
		Tools:   ToolsDeps{Invocations: recorder, InvocationOutcomes: outcomes},
	})
	sess := &api.Session{
		ID: sessionID, ProjectID: testdbseed.DefaultProjectID,
		Mode: api.SessionModeAgent, Posture: api.SessionPostureBuild,
	}
	offered := []string{"recall", terminal.OpenToolName, terminal.CloseToolName}
	plan := toolsurface.Compile(offered, nil)
	baseTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: dir, IsPrimary: true}}},
		Turn: tools.InvocationTurn{
			TurnOfferedToolNames: offered,
			TurnToolPlan:         plan,
			RecallViewGrants:     map[string]bool{"job.output": true, "terminal.output": true},
			TurnRootCount:        1,
			TurnRootCountKnown:   true,
		},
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
		History: bgprocess.ProgramHistory{Report: confine.Report{Confined: true}},
		Run: func(_ context.Context, stdout, _ io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(stdout, "job-recovery-body\n")
			return bgprocess.ProgramJobResult{
				ExitCode: 0,
				Observation: &confine.Observation{
					Applied: true,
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
	tc := api.ToolCall{ID: "call-job-rec", Name: "recall", Args: args}
	run := loop.Tools.executeToolCall(ctx, sess, sessionID, "recall job.output", nil,
		tc, baseTC, nil, 0, "asst-job-rec", api.CoordinatorRunContext{})
	if !run.invoked || run.receipt == nil {
		t.Fatalf("expected invoked recall job.output with receipt, got invoked=%v receipt=%+v content=%q", run.invoked, run.receipt, run.content)
	}
	toolMsg := api.Message{
		ID: "tool-msg-job-rec", Role: api.MessageRoleTool, Content: run.content,
		ToolResult: &api.ToolResult{Tool: "recall", ToolCallID: tc.ID, AssistantMessageID: "asst-job-rec", Content: run.content, Outcome: api.ToolResultOutcomeCompleted},
	}
	settled, err := loop.Batch.settleToolResult(ctx, tc, baseTC, toolMsg, run)
	testutil.FailErr(t, "settleToolResult job.output", err)
	if settled.receipt.Status != api.InvocationStatusCompleted || !settled.receipt.Invoked || settled.receipt.Evidence.Ref != toolMsg.ID {
		t.Fatalf("unexpected settled job receipt: %+v", settled.receipt)
	}

	// Scoped recovery with fresh recorder + fresh OutcomeStore restores the
	// exact screened recall(job.output) result once without re-dispatching.
	testutil.FailErr(t, "ReconcileToolResults 1", recovery.ReconcileToolResults(ctx, sessionID))
	testutil.FailErr(t, "RecoverSettledToolResults 2", recovery.RecoverSettledToolResults(ctx))
	msgs, err := st.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "GetMessages", err)
	assertRecoveredCompletedOutcome(t, msgs, tc.ID, "asst-job-rec", settled.receipt.ID, run.content)
	if jobDispatches.Load() != 1 || bg.Output.UnshownRefusals(sessionID, hJob) != 0 || !obs.Observed() {
		t.Fatalf("recovery altered job reader effects: dispatches=%d unshown=%d observed=%v", jobDispatches.Load(), bg.Output.UnshownRefusals(sessionID, hJob), obs.Observed())
	}

	// Same-occurrence retry through production executeToolCall + settleToolResult:
	// replays existing verified binding without issuing a new Begin or settling twice.
	retryRun := loop.Tools.executeToolCall(ctx, sess, sessionID, "recall job.output retry", nil,
		tc, baseTC, nil, 0, "asst-job-rec", api.CoordinatorRunContext{})
	if !retryRun.replayed || retryRun.receipt == nil || retryRun.receipt.ID != settled.receipt.ID || retryRun.content != run.content {
		t.Fatalf("same-occurrence retry failed: replayed=%v receipt=%+v content=%q", retryRun.replayed, retryRun.receipt, retryRun.content)
	}
	_, err = loop.Batch.settleToolResult(ctx, tc, baseTC, toolMsg, retryRun)
	testutil.FailErr(t, "settleToolResult replayed", err)
	if jobDispatches.Load() != 1 {
		t.Fatalf("same-occurrence retry redispatched reader: dispatches=%d, want 1", jobDispatches.Load())
	}

	// Revoked reach at the SAME session/project through executeOneToolCall:
	// returns RECALL_RECORD_FORBIDDEN with stored receipt unchanged, zero
	// settlement host fault, no body leak, and zero second dispatch.
	revokedTC := baseTC
	revokedTC.Turn = tools.InvocationTurn{
		TurnOfferedToolNames: []string{"recall"},
		TurnToolPlan:         toolsurface.Compile([]string{"recall"}, nil),
		TurnRootCount:        1,
		TurnRootCountKnown:   true,
	}
	revokedOut := loop.Batch.executeOneToolCall(ctx, sess, sessionID, "recall job.output revoked", nil,
		tc, revokedTC, nil, "asst-job-rec", api.CoordinatorRunContext{}, false)
	if revokedOut.endTurn != nil {
		t.Fatalf("revoked replay caused unexpected endTurn/settlement fault: %+v", revokedOut.endTurn)
	}
	res := revokedOut.toolMsg.ToolResult
	if res == nil || res.Outcome != api.ToolResultOutcomeRejected || !strings.Contains(res.Content, "RECALL_RECORD_FORBIDDEN") {
		t.Fatalf("revoked executeOneToolCall must return RECALL_RECORD_FORBIDDEN, got %+v", res)
	}
	if strings.Contains(res.Content, "job-recovery-body") {
		t.Fatalf("revoked executeOneToolCall leaked job body: %q", res.Content)
	}
	if res.Invocation == nil || res.Invocation.ID != settled.receipt.ID || res.Invocation.Status != api.InvocationStatusCompleted {
		t.Fatalf("revoked replay mutated stored receipt: %+v", res.Invocation)
	}
	if jobDispatches.Load() != 1 {
		t.Fatalf("revoked replay redispatched reader: dispatches=%d, want 1", jobDispatches.Load())
	}

	verifyDeniedJobOutputRecoveryA7(t, ctx, st, loop, recovery, sess, sessionID, hJob, baseTC, revokedTC, jobDispatches)
}

func verifyDeniedJobOutputRecoveryA7(
	t *testing.T,
	ctx context.Context,
	st *store.Repositories,
	loop *PromptLoop,
	recovery *execution.Recovery,
	sess *api.Session,
	sessionID, hJob string,
	baseTC, revokedTC tools.ToolContext,
	jobDispatches *atomic.Int32,
) {
	t.Helper()
	// Settled denied-access path: a forbidden recall(job.output) against a known
	// valid handle produces the integrated prompt-loop host_rejection contract
	// (status=error, class=host_rejection, code=RECALL_SCOPE_NOT_PERMITTED,
	// matching CT09 assertRecallScopeDenied), settles via production settleToolResult,
	// releases inflight, and recovers once by identity. Missing-handle reader
	// behavior is separately covered in the native reader parity tests.
	badArgs := map[string]any{"record": map[string]any{"view": "job.output", "params": map[string]any{"handle": hJob, "cursor": "0"}}}
	testutil.FailErr(t, "append assistant bad job call", st.Transcript.AppendMessages(ctx, sessionID, api.Message{
		ID: "asst-job-bad", Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-job-bad", Name: "recall", Args: badArgs}},
	}))
	badTC := api.ToolCall{ID: "call-job-bad", Name: "recall", Args: badArgs}
	badRun := loop.Tools.executeToolCall(ctx, sess, sessionID, "recall forbidden job.output", nil,
		badTC, revokedTC, nil, 0, "asst-job-bad", api.CoordinatorRunContext{})
	if badRun.receipt == nil || badRun.reject != nil || badRun.facts.Outcome != api.ToolResultOutcomeError {
		t.Fatalf("expected denied recall job.output error invocation with receipt, got invoked=%v reject=%+v outcome=%s receipt=%+v",
			badRun.invoked, badRun.reject, badRun.facts.Outcome, badRun.receipt)
	}
	if badRun.failure == nil || badRun.failure.Code != "RECALL_SCOPE_NOT_PERMITTED" || badRun.failure.Class != api.FailureClassHostRejection {
		t.Fatalf("expected RECALL_SCOPE_NOT_PERMITTED / host_rejection failure, got %+v", badRun.failure)
	}
	badMsg := api.Message{
		ID: "tool-msg-job-bad", Role: api.MessageRoleTool, Content: badRun.content,
		ToolResult: &api.ToolResult{Tool: "recall", ToolCallID: badTC.ID, AssistantMessageID: "asst-job-bad", Content: badRun.content, Outcome: api.ToolResultOutcomeError},
	}
	badSettled, err := loop.Batch.settleToolResult(ctx, badTC, revokedTC, badMsg, badRun)
	testutil.FailErr(t, "settleToolResult denied job.output", err)
	if badSettled.receipt == nil || badSettled.receipt.Status != api.InvocationStatusError || badSettled.receipt.Failure == nil ||
		badSettled.receipt.Failure.Code != "RECALL_SCOPE_NOT_PERMITTED" || badSettled.receipt.Failure.Class != api.FailureClassHostRejection {
		t.Fatalf("unexpected settled denied job receipt: %+v", badSettled.receipt)
	}
	testutil.FailErr(t, "ReconcileToolResults bad 1", recovery.ReconcileToolResults(ctx, sessionID))
	testutil.FailErr(t, "RecoverSettledToolResults bad 2", recovery.RecoverSettledToolResults(ctx))
	msgs, err := st.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "GetMessages bad", err)
	assertRecoveredDeniedRecall(t, msgs, badTC.ID, "asst-job-bad", badSettled.receipt.ID, "RECALL_SCOPE_NOT_PERMITTED")
	if jobDispatches.Load() != 1 {
		t.Fatalf("recovery or forbidden denial dispatched job.output: dispatches=%d, want 1", jobDispatches.Load())
	}

	// Rejection followed by same-occurrence retry with permissions restored (baseTC)
	// must NOT hang (inflight was released by settleToolResult) and must NOT
	// re-dispatch the underlying reader.
	badRetryDone := make(chan toolInvocation, 1)
	go func() {
		badRetryDone <- loop.Tools.executeToolCall(ctx, sess, sessionID, "recall forbidden job.output retry", nil,
			badTC, baseTC, nil, 0, "asst-job-bad", api.CoordinatorRunContext{})
	}()
	select {
	case badRetry := <-badRetryDone:
		if badRetry.releaseInflight != nil {
			badRetry.releaseInflight(nil, badRetry.receipt, nil)
		}
		if badRetry.invoked {
			t.Fatalf("expected denied same-occurrence retry not to succeed as invoked: %+v", badRetry)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("same-occurrence retry after denial hung (inflight slot leaked)")
	}
	if jobDispatches.Load() != 1 {
		t.Fatalf("retry after denial redispatched reader: dispatches=%d, want 1", jobDispatches.Load())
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
	tc := api.ToolCall{ID: "call-pty-rec", Name: "recall", Args: args}
	run := loop.Tools.executeToolCall(ctx, sess, sessionID, "recall terminal.output", nil,
		tc, baseTC, nil, 0, "asst-pty-rec", api.CoordinatorRunContext{})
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
	toolMsg := api.Message{
		ID: "tool-msg-pty-rec", Role: api.MessageRoleTool, Content: run.content,
		ToolResult: &api.ToolResult{Tool: "recall", ToolCallID: tc.ID, AssistantMessageID: "asst-pty-rec", Content: run.content, Outcome: api.ToolResultOutcomeCompleted},
	}
	settled, err := loop.Batch.settleToolResult(ctx, tc, baseTC, toolMsg, run)
	testutil.FailErr(t, "settleToolResult terminal.output", err)
	if settled.receipt.Status != api.InvocationStatusCompleted || !settled.receipt.Invoked || settled.receipt.Evidence.Ref != toolMsg.ID {
		t.Fatalf("unexpected settled pty receipt: %+v", settled.receipt)
	}

	// Scoped recovery with fresh recorder + fresh OutcomeStore restores the
	// exact screened recall(terminal.output) result once without re-dispatching
	// or shifting the consuming PTY cursor.
	testutil.FailErr(t, "ReconcileToolResults pty 1", recovery.ReconcileToolResults(ctx, sessionID))
	testutil.FailErr(t, "RecoverSettledToolResults pty 2", recovery.RecoverSettledToolResults(ctx))

	msgs, err := st.Transcript.GetMessages(ctx, sessionID)
	testutil.FailErr(t, "GetMessages pty", err)
	assertRecoveredCompletedOutcome(t, msgs, tc.ID, "asst-pty-rec", settled.receipt.ID, run.content)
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

func assertRecoveredCompletedOutcome(t *testing.T, msgs []api.Message, toolCallID, assistantMsgID, receiptID, wantContent string) {
	t.Helper()
	found := 0
	for _, msg := range msgs {
		res := msg.ToolResult
		if res == nil || res.ToolCallID != toolCallID {
			continue
		}
		found++
		if res.Tool != "recall" || res.AssistantMessageID != assistantMsgID || res.Outcome != api.ToolResultOutcomeCompleted {
			t.Fatalf("recovered completed result mismatch: %+v", res)
		}
		if res.Invocation == nil || res.Invocation.ID != receiptID || res.Invocation.Status != api.InvocationStatusCompleted {
			t.Fatalf("recovered completed invocation receipt mismatch: %+v", res.Invocation)
		}
		if res.Content != wantContent {
			t.Fatalf("recovered completed content mismatch:\ngot:  %q\nwant: %q", res.Content, wantContent)
		}
	}
	if found != 1 {
		t.Fatalf("recovered completed rows for %q = %d, want 1", toolCallID, found)
	}
}

func assertRecoveredDeniedRecall(t *testing.T, msgs []api.Message, toolCallID, assistantMsgID, receiptID, wantCode string) {
	t.Helper()
	found := 0
	for _, msg := range msgs {
		res := msg.ToolResult
		if res == nil || res.ToolCallID != toolCallID {
			continue
		}
		found++
		if res.Tool != "recall" || res.AssistantMessageID != assistantMsgID || res.Outcome != api.ToolResultOutcomeError {
			t.Fatalf("recovered denied result mismatch: %+v", res)
		}
		if res.Invocation == nil || res.Invocation.ID != receiptID || res.Invocation.Status != api.InvocationStatusError {
			t.Fatalf("recovered denied invocation receipt mismatch: %+v", res.Invocation)
		}
		if !strings.Contains(res.Content, wantCode) {
			t.Fatalf("recovered denial content %q missing code %q", res.Content, wantCode)
		}
	}
	if found != 1 {
		t.Fatalf("recovered denied rows for %q = %d, want 1", toolCallID, found)
	}
}

func TestFinalizeToolRunPreservesRefusalFactsPartialOutputAndOrdinaryErrors(t *testing.T) {
	ctx := t.Context()
	sess := &api.Session{
		ID: "s-finalize", ProjectID: testdbseed.DefaultProjectID,
		Mode: api.SessionModeAgent, Posture: api.SessionPostureBuild,
	}
	var afterCalls int
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Tools: ToolsDeps{
			AfterToolRun: func(_ context.Context, _ *api.Session, _ string, _ map[string]any, content string, _ bool, _ *tools.ToolInvocationOut) string {
				afterCalls++
				return content + "\nafter-hook-enrichment"
			},
		},
	})
	recallContract, ok := toolcontract.Lookup("recall")
	if !ok {
		t.Fatal("recall contract not declared")
	}
	promoteContract, ok := toolcontract.Lookup("promote_overlay")
	if !ok {
		t.Fatal("promote_overlay contract not declared")
	}
	writeContract, ok := toolcontract.Lookup("write")
	if !ok {
		t.Fatal("write contract not declared")
	}

	// 1. Rendered guidance.Refusal (pre-effect policy refusal) yields Outcome=rejected.
	preOut := &tools.ToolInvocationOut{OwnerInvoked: false}
	preRes := loop.Tools.finalizeToolRun(ctx, sess, completedToolRun{
		sessionID: sess.ID, responseID: "asst-pre",
		call:      api.ToolCall{ID: "call-pre", Name: "recall"},
		toolCtx:   tools.ToolContext{Effects: tools.InvocationEffects{Out: preOut}},
		receipt:   &api.InvocationReceipt{ID: "rcpt-pre", Tool: "recall"},
		contract:  recallContract,
		runErr:    guidance.NewRefusal("POLICY_BLOCKED", "policy denied"),
		startedAt: time.Now(),
	})
	if preRes.reject == nil || preRes.reject.Code() != "POLICY_BLOCKED" || preRes.facts.Outcome != api.ToolResultOutcomeRejected {
		t.Fatalf("expected rendered refusal Outcome=rejected, got reject=%+v outcome=%s", preRes.reject, preRes.facts.Outcome)
	}
	if preRes.invoked {
		t.Fatalf("pre-effect refusal must remain uninvoked, got invoked=true")
	}
	if preRes.failure == nil || preRes.failure.Code != "POLICY_BLOCKED" || preRes.failure.Class != api.FailureClassPolicyRejection {
		t.Fatalf("pre-effect failure metadata lost: %+v", preRes.failure)
	}

	// 2. Unrendered recall ToolReject (RECALL_SCOPE_NOT_PERMITTED) yields the exact
	// CT09/CT10 contract: Outcome=error, Class=host_rejection, Code=RECALL_SCOPE_NOT_PERMITTED.
	deniedOut := &tools.ToolInvocationOut{OwnerInvoked: false}
	deniedRes := loop.Tools.finalizeToolRun(ctx, sess, completedToolRun{
		sessionID: sess.ID, responseID: "asst-denied",
		call:      api.ToolCall{ID: "call-denied", Name: "recall"},
		toolCtx:   tools.ToolContext{Effects: tools.InvocationEffects{Out: deniedOut}},
		receipt:   &api.InvocationReceipt{ID: "rcpt-denied", Tool: "recall"},
		contract:  recallContract,
		runErr:    &toolrejection.ToolReject{Code: "RECALL_SCOPE_NOT_PERMITTED", FailureClass: api.FailureClassHostRejection},
		startedAt: time.Now(),
	})
	if deniedRes.reject != nil || deniedRes.facts.Outcome != api.ToolResultOutcomeError || deniedRes.invoked {
		t.Fatalf("denied recall contract mismatch: reject=%+v outcome=%s invoked=%v", deniedRes.reject, deniedRes.facts.Outcome, deniedRes.invoked)
	}
	if deniedRes.failure == nil || deniedRes.failure.Code != "RECALL_SCOPE_NOT_PERMITTED" || deniedRes.failure.Class != api.FailureClassHostRejection {
		t.Fatalf("denied recall failure metadata mismatch: %+v", deniedRes.failure)
	}

	// 3. Supported overlay promote operation (promote_overlay) partial-effect owner
	// failure invokes AfterToolRun and preserves output, captures, owner attribution,
	// failure class (owner_error), and delivery facts.
	partialOut := &tools.ToolInvocationOut{
		OwnerInvoked:   true,
		OwnerRef:       "owner-promote-1",
		DisplaySubject: "overlay-1",
		Facts:          guidance.ToolResultFacts{}.WithCode("DELIVERY_DIAG"),
	}
	partialRes := loop.Tools.finalizeToolRun(ctx, sess, completedToolRun{
		sessionID: sess.ID, responseID: "asst-partial",
		call:     api.ToolCall{ID: "call-partial", Name: "promote_overlay", Args: map[string]any{"job_id": "overlay-1"}},
		toolCtx:  tools.ToolContext{Effects: tools.InvocationEffects{Out: partialOut}},
		receipt:  &api.InvocationReceipt{ID: "rcpt-partial", Tool: "promote_overlay"},
		contract: promoteContract,
		output:   "partial-screened-output",
		runErr: &toolrejection.ToolReject{
			Code: "OWNER_PARTIAL_FAIL", FailureClass: api.FailureClassOwnerError, BeforeEffect: false,
		},
		startedAt: time.Now(),
	})
	if !partialRes.invoked || partialRes.facts.Outcome != api.ToolResultOutcomeError || partialRes.reject != nil {
		t.Fatalf("partial-effect owner failure misclassified: invoked=%v outcome=%s reject=%+v", partialRes.invoked, partialRes.facts.Outcome, partialRes.reject)
	}
	if afterCalls != 1 || !strings.Contains(partialRes.content, "partial-screened-output") || !strings.Contains(partialRes.content, "after-hook-enrichment") {
		t.Fatalf("partial-effect output/AfterToolRun lost: %q (afterCalls=%d)", partialRes.content, afterCalls)
	}
	if partialRes.captures.ownerRef != "owner-promote-1" || partialRes.captures.displaySubject != "overlay-1" {
		t.Fatalf("partial-effect captures lost: %+v", partialRes.captures)
	}
	if partialRes.failure == nil || partialRes.failure.Code != "OWNER_PARTIAL_FAIL" || partialRes.failure.Class != api.FailureClassOwnerError || partialRes.failure.OwnerRef != "owner-promote-1" {
		t.Fatalf("partial-effect failure ownership/class lost: %+v", partialRes.failure)
	}
	if !partialRes.facts.HasCode("DELIVERY_DIAG") {
		t.Fatalf("partial-effect delivery facts lost: %+v", partialRes.facts)
	}

	// 4. Non-hook control (write) ordinary error does NOT invoke AfterToolRun
	// and remains a non-refusal error with output and captures intact.
	ordOut := &tools.ToolInvocationOut{OwnerInvoked: true, OwnerRef: "owner-err-1"}
	ordRes := loop.Tools.finalizeToolRun(ctx, sess, completedToolRun{
		sessionID: sess.ID, responseID: "asst-ord",
		call:      api.ToolCall{ID: "call-ord", Name: "write", Args: map[string]any{"path": "plan.md"}},
		toolCtx:   tools.ToolContext{Effects: tools.InvocationEffects{Out: ordOut}},
		receipt:   &api.InvocationReceipt{ID: "rcpt-ord", Tool: "write"},
		contract:  writeContract,
		output:    "partial-err-output",
		runErr:    errors.New("ordinary boom"),
		startedAt: time.Now(),
	})
	if afterCalls != 1 {
		t.Fatalf("non-hook write error must not invoke AfterToolRun: afterCalls=%d, want 1", afterCalls)
	}
	if ordRes.reject != nil || ordRes.facts.Outcome != api.ToolResultOutcomeError || !ordRes.invoked {
		t.Fatalf("ordinary error misclassified: reject=%+v outcome=%s invoked=%v", ordRes.reject, ordRes.facts.Outcome, ordRes.invoked)
	}
	if !strings.Contains(ordRes.content, "partial-err-output") || !strings.Contains(ordRes.content, "ordinary boom") {
		t.Fatalf("ordinary error content lost: %q", ordRes.content)
	}
	if ordRes.captures.ownerRef != "owner-err-1" {
		t.Fatalf("ordinary error captures lost: %+v", ordRes.captures)
	}
}

func TestHeldVerifySaveAsPublishesOnceOnSettlementAndReplaysAcrossDuplicateDelivery(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "held-verify.db")
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertSession(t, sqlDB, "s1", testdbseed.DefaultProjectID)

	recorder := invocation.NewSQLRecorder(sqlDB)
	outcomeStore := invocation.NewOutcomeStore(sqlDB, dataDir)
	exportAdapter := invocation.NewScratchExportOutcomeAdapter(outcomeStore)
	quota := scratchexport.NewSessionQuota(1 << 20)
	exportSvc := scratchexport.NewService(quota, exportAdapter)

	scratchDir := t.TempDir()
	metaDir := t.TempDir()

	verifyArgs := map[string]any{"target": "unit", "save_as": "verify-held.json"}
	testutil.FailErr(t, "seed assistant verify call", store.NewSQL(sqlDB).Transcript.AppendMessages(ctx, "s1", api.Message{
		ID:        "asst-verify-1",
		Role:      api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "tc-verify-1", Name: "verify", Args: verifyArgs}},
	}))

	contract, ok := toolcontract.Lookup("verify")
	if !ok {
		t.Fatal("verify contract not declared")
	}
	receipt, err := recorder.Begin(ctx, invocation.BeginParams{
		ProjectID:          testdbseed.DefaultProjectID,
		SessionID:          "s1",
		AssistantMessageID: "asst-verify-1",
		ToolCallID:         "tc-verify-1",
		ToolName:           "verify",
		Contract:           contract,
		Args:               verifyArgs,
	})
	testutil.FailErr(t, "begin verify receipt", err)

	held, settledCh := heldTestRegistry(t)
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Tools: ToolsDeps{
			HeldCalls:          held,
			HeldCallBudget:     20 * time.Millisecond,
			InvocationOutcomes: outcomeStore,
		},
	})

	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()

	var producerRuns atomic.Int32
	toolCtx := tools.ToolContext{
		Invocation: tools.Invocation{ID: receipt.ID, MessageID: "asst-verify-1"},
		Identity:   tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "tc-verify-1"},
		Turn: tools.InvocationTurn{
			TurnOfferedToolSchemas: map[string]map[string]any{
				"verify": {
					"type":       "object",
					"properties": map[string]any{"save_as": map[string]any{"type": "string"}},
				},
			},
		},
		Host: tools.InvocationHost{
			SessionScratchDir:           scratchDir,
			SessionScratchExportMetaDir: metaDir,
			ScratchExport:               exportSvc,
			AuthorizeScratchWrite:       func(context.Context, scratchexport.Destination) error { return nil },
		},
	}

	call := heldToolCall{
		receipt:    receipt,
		contract:   toolcontract.Contract{DetachAfterBudget: true},
		argsDigest: receipt.ArgsDigest,
		run: func(runCtx context.Context) toolInvocation {
			producerRuns.Add(1)
			select {
			case <-release:
			case <-runCtx.Done():
			}
			return toolInvocation{
				content: `{"status":"passed","exit_code":0,"summary":"all tests green"}`,
				outcome: api.ToolResultOutcomeCompleted,
				facts:   guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeCompleted},
				invoked: true,
			}
		},
	}

	// 1. Detaches past budget: returns running handle, 0 files published yet.
	running := loop.Batch.runHeldToolCall(
		ctx,
		&api.Session{ID: "s1", ProjectID: testdbseed.DefaultProjectID},
		api.ToolCall{ID: "tc-verify-1", Name: "verify", Args: verifyArgs},
		toolCtx,
		call,
	)
	var handoff heldcall.Result
	testutil.FailErr(t, "decode verify handoff", json.Unmarshal([]byte(running.content), &handoff))
	if !handoff.Running || handoff.Handle == "" {
		t.Fatalf("expected running handoff, got %+v", handoff)
	}
	if _, statErr := os.Stat(filepath.Join(scratchDir, "verify-held.json")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("pending held verify must not publish scratch file before settlement: %v", statErr)
	}

	// 2. Release held verify -> SettlePendingVerifySaveAs publishes once on settlement.
	releaseOnce()
	settled := settledHeldResult(t, held, settledCh, handoff.Handle)
	if !strings.Contains(settled.Content, `"@scratch/verify-held.json"`) {
		t.Fatalf("settled held verify missing saved path: %s", settled.Content)
	}
	if producerRuns.Load() != 1 {
		t.Fatalf("expected 1 producer run, got %d", producerRuns.Load())
	}
	savedRaw, err := os.ReadFile(filepath.Join(scratchDir, "verify-held.json"))
	testutil.FailErr(t, "read published verify scratch file", err)
	if !strings.Contains(string(savedRaw), `"all tests green"`) {
		t.Fatalf("published verify file missing payload: %s", string(savedRaw))
	}

	// 3. Duplicate delivery & restart replay return the exact durable outcome
	// without re-running the producer or re-publishing.
	dupContent, dupErr := native.SettlePendingVerifySaveAs(ctx, toolCtx, "verify-held.json", `{"status":"passed","exit_code":0,"summary":"duplicate delivery"}`)
	testutil.FailErr(t, "duplicate SettlePendingVerifySaveAs", dupErr)
	if dupContent != settled.Content {
		t.Fatalf("duplicate settlement did not replay original outcome:\ngot:  %s\nwant: %s", dupContent, settled.Content)
	}
	restartedSvc := scratchexport.NewService(scratchexport.NewSessionQuota(1<<20), invocation.NewScratchExportOutcomeAdapter(invocation.NewOutcomeStore(sqlDB, dataDir)))
	_, replayed, found, err := restartedSvc.LookupReplay(ctx, "s1", receipt.ID, scratchDir, metaDir, "verify-held.json", func(context.Context, scratchexport.Destination) error { return nil })
	testutil.FailErr(t, "restart LookupReplay", err)
	if !found || !replayed.Succeeded || replayed.ResponseBody != settled.Content {
		t.Fatalf("restart replay mismatch: found=%v out=%+v", found, replayed)
	}
	if producerRuns.Load() != 1 {
		t.Fatalf("replay re-invoked producer: %d", producerRuns.Load())
	}
}
