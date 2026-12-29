package promptloop_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eval/episode"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// recordingRecorder is an in-memory invocation ledger.
type recordingRecorder struct {
	mu       sync.Mutex
	begun    []invocation.Start
	settled  map[string]invocation.Settlement
	receipts map[string]*api.InvocationReceipt
}

func newRecordingRecorder() *recordingRecorder {
	return &recordingRecorder{
		settled:  map[string]invocation.Settlement{},
		receipts: map[string]*api.InvocationReceipt{},
	}
}

func (r *recordingRecorder) Begin(_ context.Context, in invocation.Start) (*api.InvocationReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.begun = append(r.begun, in)
	receipt := &api.InvocationReceipt{
		ID: uuid.NewString(), Tool: in.ToolName, ToolCallID: in.ToolCallID,
		Owner: in.Contract.Owner, Lifecycle: in.Contract.Lifecycle.String(),
		EvidencePolicy: string(in.Contract.Evidence()),
		Status:         api.InvocationStatusRunning,
	}
	r.receipts[receipt.ID] = receipt
	return receipt, nil
}

func (r *recordingRecorder) MarkStarted(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if receipt := r.receipts[id]; receipt != nil {
		receipt.OwnerStarted = true
		receipt.Invoked = nil
	}
	return nil
}

func (r *recordingRecorder) Settle(_ context.Context, id string, in invocation.Settlement) (*api.InvocationReceipt, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	receipt, ok := r.receipts[id]
	if !ok {
		return nil, errors.New("settle for an unknown receipt")
	}
	if _, already := r.settled[id]; already {
		return nil, errors.New("receipt settled twice")
	}
	r.settled[id] = in
	receipt.Status = in.Status
	if in.InvokedUnknown {
		receipt.Invoked = nil
	} else {
		receipt.Invoked = api.InvocationInvokedPtr(in.Invoked)
	}
	receipt.Evidence = api.InvocationEvidence{Kind: in.EvidenceKind, Ref: in.EvidenceRef, OwnerRef: in.OwnerRef}
	receipt.SourceVerdict = in.SourceVerdict
	return receipt, nil
}

func (r *recordingRecorder) ListSession(context.Context, string) ([]api.InvocationReceipt, error) {
	return nil, nil
}

func (r *recordingRecorder) ListSessionPage(context.Context, string, string, int) (api.InvocationReceiptList, error) {
	return api.InvocationReceiptList{}, nil
}

func (r *recordingRecorder) InterruptRunning(context.Context) (int64, error) { return 0, nil }

// only returns the single begun call and its settlement.
func (r *recordingRecorder) only(t *testing.T) (invocation.Start, invocation.Settlement) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.begun) != 1 {
		t.Fatalf("ledger opened %d receipts, want exactly 1", len(r.begun))
	}
	if len(r.settled) != 1 {
		t.Fatalf("ledger settled %d of 1 receipt; a receipt left running is only closed by a restart", len(r.settled))
	}
	for _, settlement := range r.settled {
		return r.begun[0], settlement
	}
	return invocation.Start{}, invocation.Settlement{}
}

// readCallDeps wires one `read` call the mock model makes, against a ledger.
func readCallDeps(t *testing.T, rec *recordingRecorder) (promptloop.PromptLoopDeps, *store.Repositories) {
	t.Helper()
	reg := toolstest.NewRegistry()
	_ = reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		t.Fatal("subsystem owner ran: the pre-invoke hook was supposed to answer this call")
		return "", nil
	})
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(sessionStore)
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("review", []llm.MockToolCall{
		{ID: "tc1", Name: "read", Args: map[string]any{"path": "a.go"}},
	})})
	deps.Context.Tools = reg
	deps.Tools.Invocations = rec
	return deps, sessionStore
}

func runReadCall(t *testing.T, deps promptloop.PromptLoopDeps, sessionStore *store.Repositories) {
	t.Helper()
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess,
		History: userHistory("review"), ProfileID: "explore_readonly",
	})
	testutil.FailErr(t, "loop.Run", err)
}

// The ledger records a hook result produced before the subsystem owner runs.
func TestHostAnsweredToolCallSettlesOnTheLedger(t *testing.T) {
	rec := newRecordingRecorder()
	deps, sessionStore := readCallDeps(t, rec)
	deps.Tools.BeforeToolRun = func(context.Context, *api.Session, []api.Message, string, map[string]any) (string, bool, error) {
		return "answered by the host", true, nil
	}
	runReadCall(t, deps, sessionStore)

	start, settlement := rec.only(t)
	if start.ToolName != "read" || start.ToolCallID != "tc1" {
		t.Fatalf("receipt opened for %s/%s, want read/tc1", start.ToolName, start.ToolCallID)
	}
	if settlement.Status != api.InvocationStatusCompleted {
		t.Fatalf("status = %q, want completed: the call did produce a result", settlement.Status)
	}
	if settlement.Invoked {
		t.Fatal("invoked = true, but no subsystem owner ran; invoked separates a host answer from an execution")
	}
	if settlement.EvidenceKind != "host_answer" {
		t.Fatalf("evidence kind = %q, want host_answer: the contract's own evidence would claim proof nobody produced",
			settlement.EvidenceKind)
	}
}

// A refusal past definition selection settles as rejected.
func TestPreInvokeRefusalSettlesOnTheLedger(t *testing.T) {
	rec := newRecordingRecorder()
	deps, sessionStore := readCallDeps(t, rec)
	deps.Tools.BeforeToolRun = func(context.Context, *api.Session, []api.Message, string, map[string]any) (string, bool, error) {
		return "", false, errors.New("refused before the subsystem owner")
	}
	runReadCall(t, deps, sessionStore)

	_, settlement := rec.only(t)
	if settlement.Status != api.InvocationStatusRejected {
		t.Fatalf("status = %q, want rejected", settlement.Status)
	}
	if settlement.Invoked {
		t.Fatal("invoked = true, but the hook refused before the subsystem owner")
	}
	if settlement.Failure == nil {
		t.Fatal("a non-completed receipt carries no failure; the ledger cannot say why it ended")
	}
}

// Refusal before definition selection opens no receipt.
func TestOffSurfaceToolOpensNoReceipt(t *testing.T) {
	rec := newRecordingRecorder()
	reg := toolstest.NewRegistry()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(sessionStore)
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("review", []llm.MockToolCall{
		{ID: "tc1", Name: "no_such_tool", Args: map[string]any{}},
	})})
	deps.Context.Tools = reg
	deps.Tools.Invocations = rec
	runReadCall(t, deps, sessionStore)

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.begun) != 0 {
		t.Fatalf("ledger opened %d receipts for a tool with no definition, want 0", len(rec.begun))
	}
}

// The ledger settles the subsystem owner's source verdict.
func TestStatedSourceVerdictReachesTheLedger(t *testing.T) {
	rec := newRecordingRecorder()
	reg := toolstest.NewRegistry()
	_ = reg.Register("command", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.SourceRun = &tools.SourceRunCapture{
				Command: "./check.sh", ExitCode: 0, Verdict: api.SourceVerdictPassed,
			}
		}
		return `{"ok":true,"exit_code":0}`, nil
	})
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(sessionStore)
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("review", []llm.MockToolCall{
		{ID: "tc1", Name: "command", Args: map[string]any{"command": "./check.sh"}},
	})})
	deps.Context.Tools = reg
	deps.Tools.Invocations = rec
	runReadCall(t, deps, sessionStore)

	_, settlement := rec.only(t)
	if settlement.Status != api.InvocationStatusCompleted {
		t.Fatalf("status = %q, want completed", settlement.Status)
	}
	if settlement.SourceVerdict != api.SourceVerdictPassed {
		t.Fatalf("settled verdict = %q, want %q", settlement.SourceVerdict, api.SourceVerdictPassed)
	}
}

// A subsystem owner that ran no source states no verdict.
func TestOwnerWithoutSourceRunSettlesNoVerdict(t *testing.T) {
	rec := newRecordingRecorder()
	reg := toolstest.NewRegistry()
	_ = reg.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "file contents", nil
	})
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	deps := promptloop.StoreDeps(sessionStore)
	deps.Context.Limits = loopTestLimits(2)
	deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("review", []llm.MockToolCall{
		{ID: "tc1", Name: "read", Args: map[string]any{"path": "a.go"}},
	})})
	deps.Context.Tools = reg
	deps.Tools.Invocations = rec
	runReadCall(t, deps, sessionStore)

	_, settlement := rec.only(t)
	if settlement.SourceVerdict != "" {
		t.Fatalf("settled verdict = %q for a subsystem owner that ran no source", settlement.SourceVerdict)
	}
}

// A coded refusal is routed into the next turn, so the batch writes its card.
// The settled ledger row travels with it; worker completion proof reads
// receipts off transcript rows.
func TestGuidanceRejectedCallCarriesItsReceiptToTheCard(t *testing.T) {
	rec := newRecordingRecorder()
	deps, sessionStore := readCallDeps(t, rec)
	deps.Tools.BeforeToolRun = func(context.Context, *api.Session, []api.Message, string, map[string]any) (string, bool, error) {
		return "", false, guidance.NewRefusal(policycode.ToolArgsInvalid, "Rejected: no.\nCode: TOOL_ARGS_INVALID")
	}

	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess,
		History: userHistory("review"), ProfileID: "explore_readonly",
	})
	testutil.FailErr(t, "loop.Run", err)

	_, settlement := rec.only(t)
	if settlement.Status != api.InvocationStatusRejected {
		t.Fatalf("status = %q, want rejected", settlement.Status)
	}

	msgs, err := sessionStore.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "read transcript", err)
	for _, msg := range msgs {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		if msg.ToolResult.ToolCallID != "tc1" {
			continue
		}
		if msg.ToolResult.Invocation == nil {
			t.Fatal("the reject card names no invocation; its settled ledger row is unreachable from the transcript")
		}
		if msg.ToolResult.Invocation.Status != api.InvocationStatusRejected {
			t.Fatalf("card receipt status = %q, want rejected", msg.ToolResult.Invocation.Status)
		}
		return
	}
	t.Fatal("no tool card was written for the refused call")
}

func TestInvocationSettlementMatchesEffectsAndRefusal(t *testing.T) {
	for _, want := range []struct {
		name           string
		beforeEffect   bool
		programState   api.CommandProgramState
		programStarted bool
		deliveryReject bool
		status         api.InvocationStatus
		invoked        bool
		code           policycode.Code
	}{
		{name: "owner precondition", beforeEffect: true, status: api.InvocationStatusRejected, code: policycode.ProgressItemNotFound},
		{name: "owner refused", status: api.InvocationStatusRejected, invoked: true, code: policycode.AskUserOptionsForbidden},
		{name: "program stopped before any operation", programState: "rejected", status: api.InvocationStatusRejected, code: policycode.CommandOptionUnsupported},
		{name: "program stopped after an operation", programState: "rejected", programStarted: true, status: api.InvocationStatusRejected, invoked: true, code: policycode.CommandOptionUnsupported},
		{name: "program stopped at the control plane", programState: "rejected", status: api.InvocationStatusRejected, code: policycode.SandboxControlPlaneDenied},
		{name: "program ran to exit", programState: "completed", programStarted: true, status: api.InvocationStatusCompleted, invoked: true},
		{name: "program exited but delivery was refused", programState: "completed", programStarted: true, deliveryReject: true, status: api.InvocationStatusRejected, invoked: true, code: policycode.CommandOutputScreenLimit},
	} {
		t.Run(want.name, func(t *testing.T) {
			rec := newRecordingRecorder()
			deps, mem := readCallDeps(t, rec)
			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register fixture handler", reg.Register("read", func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
				if want.programState == "" {
					return "", toolrejection.RenderReject(&toolrejection.ToolReject{Code: want.code, BeforeEffect: want.beforeEffect}, nil)
				}
				status := 0
				tc.Effects.Out.CommandProgram = &api.CommandProgramReceipt{
					ID: "program", ParentReceiptID: tc.Invocation.ID, State: want.programState, StopCode: want.code.String(), StatusCode: &status,
				}
				tc.Effects.Out.CommandStarted = want.programStarted
				if want.deliveryReject {
					tc.Effects.Out.CommandProgram.StopCode = ""
					tc.Effects.Out.CommandDeliveryReject = &toolrejection.ToolReject{Code: want.code, Data: map[string]any{"maximum": 8}}
				}
				return "fixture command outcome", nil
			}))
			deps.Context.Tools = reg
			runReadCall(t, deps, mem)
			_, settlement := rec.only(t)
			code := ""
			if settlement.Failure != nil {
				code = settlement.Failure.Code
			}
			if settlement.Status != want.status || settlement.Invoked != want.invoked || code != want.code.String() {
				t.Fatalf("settlement = (%q, %v, %q), want (%q, %v, %q)", settlement.Status, settlement.Invoked, code, want.status, want.invoked, want.code)
			}
			if want.code.String() == policycode.SandboxControlPlaneDenied.String() &&
				(settlement.Isolation == nil || settlement.Isolation.Code != want.code.String() ||
					settlement.Failure.Class != api.FailureClassIsolationRejection || settlement.Failure.Retryable) {
				t.Fatalf("missing terminal isolation facts: %+v", settlement)
			}
		})
	}
}

func TestInterruptedInvocationBeforeDuringAndAfterWork(t *testing.T) {
	for _, toolName := range []string{"read", "write"} {
		for _, stage := range []string{"before_start", "during_work", "after_work"} {
			for _, mode := range []string{"restart", "user_stop", "user_stop_cancel"} {
				if stage == "after_work" && mode == "user_stop_cancel" {
					continue
				}
				t.Run(toolName+"/"+stage+"/"+mode, func(t *testing.T) {
					database := testdbfixture.Open(t, "interrupted.db")
					testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
					testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
					recorder := invocation.NewSQLRecorder(database)
					sessionStore := store.NewSQL(database)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()

					sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
					testutil.FailErr(t, "create session", err)

					contract, ok := toolcontract.Lookup(toolName)
					if !ok {
						t.Fatalf("%s contract missing", toolName)
					}
					args := map[string]any{"path": "a.txt"}
					if toolName == "write" {
						args["content"] = "hello"
					}

					enteredHook := make(chan struct{})
					releaseHook := make(chan struct{})
					enteredHandler := make(chan struct{})
					releaseHandler := make(chan struct{})
					var handlerCalls atomic.Int32

					reg := toolstest.NewRegistry()
					testutil.FailErr(t, "register "+toolName, reg.Register(toolName, func(runCtx context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
						handlerCalls.Add(1)
						if stage == "during_work" {
							close(enteredHandler)
							select {
							case <-releaseHandler:
								return "done", nil
							case <-runCtx.Done():
								return "", runCtx.Err()
							}
						}
						return "done", nil
					}))

					deps := promptloop.StoreDeps(sessionStore)
					deps.Context.Limits = loopTestLimits(2)
					deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("run tool", []llm.MockToolCall{
						{ID: "tc-1", Name: toolName, Args: args},
					})})
					deps.Context.Tools = reg
					deps.Tools.Invocations = recorder
					if stage == "before_start" {
						deps.Tools.BeforeToolRun = func(hookCtx context.Context, _ *api.Session, _ []api.Message, _ string, _ map[string]any) (string, bool, error) {
							close(enteredHook)
							select {
							case <-releaseHook:
								return "", false, nil
							case <-hookCtx.Done():
								return "", false, hookCtx.Err()
							}
						}
					}

					loop := promptloop.NewPromptLoopForTest(deps)
					done := make(chan error, 1)
					go func() {
						_, runErr := loop.Run(ctx, promptloop.PromptRunInput{
							SessionID: sess.ID, Session: sess,
							History: userHistory("run tool"), ProfileID: "implement",
						})
						done <- runErr
					}()

					switch stage {
					case "before_start":
						select {
						case <-enteredHook:
						case runErr := <-done:
							t.Fatalf("loop ended before hook ran: %v", runErr)
						}
						switch mode {
						case "restart":
							count, err := recorder.InterruptRunning(t.Context())
							testutil.FailErr(t, "interrupt running", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							close(releaseHook)
						case "user_stop":
							count, err := recorder.InterruptRunningSession(t.Context(), sess.ID)
							testutil.FailErr(t, "interrupt session", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							close(releaseHook)
						case "user_stop_cancel":
							cancel()
						}
						<-done
					case "during_work":
						select {
						case <-enteredHandler:
						case runErr := <-done:
							t.Fatalf("loop ended before handler ran: %v", runErr)
						}
						switch mode {
						case "restart":
							count, err := recorder.InterruptRunning(t.Context())
							testutil.FailErr(t, "interrupt running", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							close(releaseHandler)
						case "user_stop":
							count, err := recorder.InterruptRunningSession(t.Context(), sess.ID)
							testutil.FailErr(t, "interrupt session", err)
							if count != 1 {
								t.Fatalf("interrupted = %d, want 1", count)
							}
							cancel()
						case "user_stop_cancel":
							cancel()
						}
						<-done
					case "after_work":
						<-done
						var count int64
						if mode == "restart" {
							count, err = recorder.InterruptRunning(t.Context())
						} else {
							count, err = recorder.InterruptRunningSession(t.Context(), sess.ID)
						}
						testutil.FailErr(t, "interrupt after work", err)
						if count != 0 {
							t.Fatalf("interrupted after work = %d, want 0", count)
						}
					}

					receipts, err := recorder.ListSession(t.Context(), sess.ID)
					testutil.FailErr(t, "list receipts", err)
					if len(receipts) != 1 {
						t.Fatalf("receipts = %d, want 1", len(receipts))
					}
					ev := &episode.Evidence{Sessions: []episode.Session{{ID: sess.ID, Invocations: receipts}}}
					ops, err := ev.ReadOperations(t.Context(), recorder)
					testutil.FailErr(t, "read operations", err)
					if len(ops) != 1 {
						t.Fatalf("ops = %d, want 1", len(ops))
					}
					assertInterruptedInvocationOutcome(t, stage, contract, handlerCalls.Load(), receipts[0], ops[0])
				})
			}
		}
	}
}

func assertInterruptedInvocationOutcome(t *testing.T, stage string, contract toolcontract.Contract, calls int32, rec api.InvocationReceipt, op episode.Operation) {
	t.Helper()
	switch stage {
	case "before_start":
		if calls != 0 {
			t.Fatalf("handler ran %d times despite interruption before start", calls)
		}
		if rec.OwnerStarted || !rec.NotInvoked() {
			t.Fatalf("before_start receipt = %+v, want owner_started=false invoked=false", rec)
		}
		if rec.Status != api.InvocationStatusInterrupted || rec.Failure == nil || rec.Failure.Code != policycode.ToolOwnerInterrupted.String() || !rec.Failure.Retryable {
			t.Fatalf("before_start receipt = %+v, want interrupted TOOL_OWNER_INTERRUPTED retryable=true", rec)
		}
		if op.EffectState != episode.EffectsNone {
			t.Fatalf("before_start EffectState = %q, want %q", op.EffectState, episode.EffectsNone)
		}
	case "during_work":
		if calls != 1 {
			t.Fatalf("handler ran %d times, want 1", calls)
		}
		wantRetryable := contract.Recovery() == toolcontract.RecoveryNone
		if rec.Status != api.InvocationStatusInterrupted || !rec.OwnerStarted || !rec.InvokedUnknown() {
			t.Fatalf("during_work receipt = %+v, want interrupted owner_started=true invoked=unknown", rec)
		}
		if rec.Failure == nil || rec.Failure.Retryable != wantRetryable {
			t.Fatalf("during_work failure = %+v, want retryable=%v", rec.Failure, wantRetryable)
		}
		if op.EffectState != episode.EffectsUnknown {
			t.Fatalf("during_work EffectState = %q, want %q", op.EffectState, episode.EffectsUnknown)
		}
	case "after_work":
		if calls != 1 {
			t.Fatalf("handler ran %d times, want 1", calls)
		}
		if rec.Status != api.InvocationStatusCompleted || !rec.OwnerStarted || !rec.WasInvoked() || rec.Failure != nil {
			t.Fatalf("after_work receipt = %+v, want completed owner_started=true invoked=true", rec)
		}
		if op.EffectState != episode.EffectsKnown {
			t.Fatalf("after_work EffectState = %q, want %q", op.EffectState, episode.EffectsKnown)
		}
	}
}

func TestCanceledToolRunWithLiveParentContextSettlesAsInterrupted(t *testing.T) {
	for _, toolName := range []string{"read", "write"} {
		t.Run(toolName, func(t *testing.T) {
			database := testdbfixture.Open(t, "canceled-live-parent.db")
			testdbseed.InsertProject(t, database, testdbseed.DefaultProjectID)
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			recorder := invocation.NewSQLRecorder(database)
			sessionStore := store.NewSQL(database)

			sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			contract, ok := toolcontract.Lookup(toolName)
			if !ok {
				t.Fatalf("%s contract missing", toolName)
			}
			args := map[string]any{"path": "a.txt"}
			if toolName == "write" {
				args["content"] = "hello"
			}

			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register "+toolName, reg.Register(toolName, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				return "", context.Canceled
			}))

			deps := promptloop.StoreDeps(sessionStore)
			deps.Context.Limits = loopTestLimits(2)
			deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("run tool", []llm.MockToolCall{
				{ID: "tc-1", Name: toolName, Args: args},
			})})
			deps.Context.Tools = reg
			deps.Tools.Invocations = recorder

			loop := promptloop.NewPromptLoopForTest(deps)
			_, err = loop.Run(t.Context(), promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess,
				History: userHistory("run tool"), ProfileID: "implement",
			})
			testutil.FailErr(t, "loop.Run", err)

			receipts, err := recorder.ListSession(t.Context(), sess.ID)
			testutil.FailErr(t, "list receipts", err)
			if len(receipts) != 1 {
				t.Fatalf("receipts = %d, want 1", len(receipts))
			}
			rec := receipts[0]
			wantRetryable := contract.Recovery() == toolcontract.RecoveryNone
			if rec.Status != api.InvocationStatusInterrupted || !rec.OwnerStarted || !rec.InvokedUnknown() {
				t.Fatalf("receipt = %+v, want interrupted owner_started=true invoked=unknown", rec)
			}
			if rec.Failure == nil || rec.Failure.Code != policycode.ToolOwnerInterrupted.String() || rec.Failure.Class != "interrupted" || rec.Failure.Retryable != wantRetryable {
				t.Fatalf("failure = %+v, want TOOL_OWNER_INTERRUPTED retryable=%v", rec.Failure, wantRetryable)
			}
		})
	}
}

func TestUpgradedReleasedChatAgreesOnInterruptedAndNeverStartedReceipts(t *testing.T) {
	anchortestsetup.Install()
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })

	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "testdata", "upgrade-corpus", "1.0.2", "store.db"))
	testutil.FailErr(t, "read released 1.0.2 store", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released store", os.WriteFile(path, raw, 0o600))

	source, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	_, err = source.ExecContext(t.Context(), `
		INSERT INTO projects(id,last_opened_at,created_at)
		VALUES('fixture-project','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO sessions(id,project_id,owner_person_id,posture,created_at,activity_at,updated_at)
		VALUES('fixture-session','fixture-project',(SELECT id FROM people WHERE role='owner'),'build','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
		INSERT INTO invocation_receipts (
			id, project_id, session_id, tool_call_id, tool_name, contract_digest, args_digest,
			owner, lifecycle, reversibility, evidence_policy, recovery_policy,
			status, invoked, evidence_kind, failure_code, failure_class, failure_retryable,
			failure_owner_ref, started_at, settled_at
		) VALUES
			('int-cmd', 'fixture-project', 'fixture-session', 'tc-int-cmd', 'command', 'cd', 'ad-1', 'command', 'effect_attempt', 'irreversible', 'attempt', 'abandon', 'interrupted', 0, 'recovery', 'TOOL_OWNER_INTERRUPTED', 'interrupted', 1, 'command', '2026-01-01T00:00:01Z', '2026-01-01T00:00:05Z'),
			('rej-cmd', 'fixture-project', 'fixture-session', 'tc-rej-cmd', 'command', 'cd', 'ad-2', 'command', 'effect_attempt', 'irreversible', 'attempt', 'abandon', 'rejected', 0, 'rejection', 'COMMAND_NOT_FOUND', 'host_rejection', 0, 'command', '2026-01-01T00:00:02Z', '2026-01-01T00:00:02Z'),
			('rej-write', 'fixture-project', 'fixture-session', 'tc-rej-write', 'write', 'cd', 'ad-3', 'filesystem', 'effect_attempt', 'reversible', 'attempt', 'abandon', 'rejected', 0, 'rejection', 'PROGRESS_MISSING', 'host_rejection', 0, 'filesystem', '2026-01-01T00:00:03Z', '2026-01-01T00:00:03Z');
		INSERT INTO session_entries(id, session_id, ord, resource_kind, resource_id, created_at)
		VALUES
			('msg-user', 'fixture-session', 1, 'utterance', 'msg-user', '2026-01-01T00:00:00Z'),
			('msg-asst', 'fixture-session', 2, 'utterance', 'msg-asst', '2026-01-01T00:00:01Z'),
			('msg-int-cmd', 'fixture-session', 3, 'utterance', 'msg-int-cmd', '2026-01-01T00:00:05Z'),
			('msg-rej-cmd', 'fixture-session', 4, 'utterance', 'msg-rej-cmd', '2026-01-01T00:00:05Z'),
			('msg-rej-write', 'fixture-session', 5, 'utterance', 'msg-rej-write', '2026-01-01T00:00:05Z'),
			('msg-orphan-int', 'fixture-session', 6, 'utterance', 'msg-orphan-int', '2026-01-01T00:00:05Z');
		INSERT INTO messages(id, entry_id, session_id, role, content, origin, authority, trust_tier, ord, seq, ts)
		VALUES
			('msg-user', 'msg-user', 'fixture-session', 'user', 'Run deploy and update notes', 'user', 'user', 'trusted', 1, 1, '2026-01-01T00:00:00Z'),
			('msg-asst', 'msg-asst', 'fixture-session', 'assistant', '', 'model', 'none', 'trusted', 2, 2, '2026-01-01T00:00:01Z');
		INSERT INTO messages(id, entry_id, session_id, role, content, tool_result_json, origin, authority, trust_tier, ord, seq, ts)
		VALUES
			('msg-int-cmd', 'msg-int-cmd', 'fixture-session', 'tool', 'interrupted deploy', '{"content":"interrupted deploy","tool":"command","tool_call_id":"tc-int-cmd","assistant_message_id":"msg-asst","tool_args":{"command":"deploy.sh","cwd":"."},"outcome":"error","codes":["TOOL_OWNER_INTERRUPTED"],"invocation":{"id":"int-cmd","tool":"command","tool_call_id":"tc-int-cmd","contract_digest":"cd","args_digest":"ad-1","owner":"command","lifecycle":"effect_attempt","reversibility":"irreversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"interrupted","invoked":false,"evidence":{"kind":"recovery"},"failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true,"owner_ref":"command"},"started_at":"2026-01-01T00:00:01Z","settled_at":"2026-01-01T00:00:05Z"}}', 'tool', 'none', 'untrusted', 3, 3, '2026-01-01T00:00:05Z'),
			('msg-rej-cmd', 'msg-rej-cmd', 'fixture-session', 'tool', 'command not found', '{"content":"command not found","tool":"command","tool_call_id":"tc-rej-cmd","assistant_message_id":"msg-asst","tool_args":{"command":"missing-bin","cwd":"."},"outcome":"rejected","codes":["COMMAND_NOT_FOUND"],"invocation":{"id":"rej-cmd","tool":"command","tool_call_id":"tc-rej-cmd","contract_digest":"cd","args_digest":"ad-2","owner":"command","lifecycle":"effect_attempt","reversibility":"irreversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"rejected","invoked":false,"evidence":{"kind":"rejection"},"failure":{"code":"COMMAND_NOT_FOUND","class":"host_rejection","retryable":false,"owner_ref":"command"},"started_at":"2026-01-01T00:00:02Z","settled_at":"2026-01-01T00:00:02Z"}}', 'tool', 'none', 'untrusted', 4, 4, '2026-01-01T00:00:05Z'),
			('msg-rej-write', 'msg-rej-write', 'fixture-session', 'tool', 'progress missing', '{"content":"progress missing","tool":"write","tool_call_id":"tc-rej-write","assistant_message_id":"msg-asst","tool_args":{"path":"notes.txt"},"outcome":"rejected","codes":["PROGRESS_MISSING"],"invocation":{"id":"rej-write","tool":"write","tool_call_id":"tc-rej-write","contract_digest":"cd","args_digest":"ad-3","owner":"filesystem","lifecycle":"effect_attempt","reversibility":"reversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"rejected","invoked":false,"evidence":{"kind":"rejection"},"failure":{"code":"PROGRESS_MISSING","class":"host_rejection","retryable":false,"owner_ref":"filesystem"},"started_at":"2026-01-01T00:00:03Z","settled_at":"2026-01-01T00:00:03Z"}}', 'tool', 'none', 'untrusted', 5, 5, '2026-01-01T00:00:05Z'),
			('msg-orphan-int', 'msg-orphan-int', 'fixture-session', 'tool', 'orphan interrupted', '{"content":"orphan interrupted","tool":"write","tool_call_id":"tc-orphan-int","assistant_message_id":"msg-asst","tool_args":{"path":"orphan.txt"},"outcome":"error","codes":["TOOL_OWNER_INTERRUPTED"],"invocation":{"id":"gone-receipt","tool":"write","tool_call_id":"tc-orphan-int","contract_digest":"cd","args_digest":"ad-4","owner":"filesystem","lifecycle":"effect_attempt","reversibility":"reversible","evidence_policy":"attempt","recovery_policy":"abandon","status":"interrupted","invoked":false,"evidence":{"kind":"recovery"},"failure":{"code":"TOOL_OWNER_INTERRUPTED","class":"interrupted","retryable":true,"owner_ref":"filesystem"},"started_at":"2026-01-01T00:00:04Z","settled_at":"2026-01-01T00:00:05Z"}}', 'tool', 'none', 'untrusted', 6, 6, '2026-01-01T00:00:05Z');
		INSERT INTO compaction_views(session_id, generation, view_json, covered_through_ord, covered_through_message_id, source_seq, created_at)
		VALUES('fixture-session', 1, '{"format":1,"messages":[{"id":"msg-int-cmd","role":"tool","tool_result":{"invocation":{"id":"int-cmd","status":"interrupted","invoked":false}}}]}', 3, 'msg-int-cmd', 3, '2026-01-01T00:00:05Z');`)
	testutil.FailErr(t, "seed released chat and receipts", err)
	testutil.FailErr(t, "close released store", source.Close())

	testutil.FailErr(t, "upgrade released store", db.UpgradeStaged(t.Context(), path))

	upgraded, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	defer upgraded.Close()

	// 1. Ledger agrees: interrupted call has unknown invoked and retryable=false;
	// never-started calls keep invoked=false.
	ledgerList, err := invocation.NewSQLRecorder(upgraded).ListSession(t.Context(), "fixture-session")
	testutil.FailErr(t, "list upgraded ledger receipts", err)
	ledgerByID := make(map[string]api.InvocationReceipt, len(ledgerList))
	for _, r := range ledgerList {
		ledgerByID[r.ID] = r
	}
	intLedger := ledgerByID["int-cmd"]
	if !intLedger.InvokedUnknown() || !intLedger.OwnerStarted || intLedger.Failure == nil || intLedger.Failure.Retryable {
		t.Fatalf("ledger int-cmd = %+v, want unknown invoked, owner_started=true, retryable=false", intLedger)
	}
	for _, id := range []string{"rej-cmd", "rej-write"} {
		rejLedger := ledgerByID[id]
		if !rejLedger.NotInvoked() || rejLedger.OwnerStarted {
			t.Fatalf("ledger %s = %+v, want invoked=false, owner_started=false", id, rejLedger)
		}
	}

	// 2. Reopened chat agrees, and unrelated fields are untouched.
	messages, err := store.ReadMessages(t.Context(), db.New(upgraded), "fixture-session")
	testutil.FailErr(t, "reopen upgraded chat", err)
	msgByID := make(map[string]api.Message, len(messages))
	for _, m := range messages {
		msgByID[m.ID] = m
	}
	intMsg := msgByID["msg-int-cmd"]
	if intMsg.ToolResult == nil || intMsg.ToolResult.Invocation == nil || !intMsg.ToolResult.Invocation.InvokedUnknown() || !intMsg.ToolResult.Invocation.OwnerStarted || intMsg.ToolResult.Invocation.Failure == nil || intMsg.ToolResult.Invocation.Failure.Retryable {
		t.Fatalf("reopened msg-int-cmd = %+v, want unknown invoked, owner_started=true, retryable=false", intMsg.ToolResult)
	}
	if intMsg.Content != "interrupted deploy" || intMsg.ToolResult.ToolArgs["command"] != "deploy.sh" {
		t.Fatalf("reopened msg-int-cmd mutated unrelated fields: content=%q args=%+v", intMsg.Content, intMsg.ToolResult.ToolArgs)
	}
	orphanMsg := msgByID["msg-orphan-int"]
	if orphanMsg.ToolResult == nil || orphanMsg.ToolResult.Invocation == nil || !orphanMsg.ToolResult.Invocation.InvokedUnknown() || !orphanMsg.ToolResult.Invocation.OwnerStarted || orphanMsg.ToolResult.Invocation.Failure == nil || orphanMsg.ToolResult.Invocation.Failure.Retryable {
		t.Fatalf("reopened msg-orphan-int = %+v, want unknown invoked, owner_started=true, retryable=false", orphanMsg.ToolResult)
	}
	for _, id := range []string{"msg-rej-cmd", "msg-rej-write"} {
		rejMsg := msgByID[id]
		if rejMsg.ToolResult == nil || rejMsg.ToolResult.Invocation == nil || !rejMsg.ToolResult.Invocation.NotInvoked() || rejMsg.ToolResult.Invocation.OwnerStarted {
			t.Fatalf("reopened %s = %+v, want invoked=false, owner_started=false", id, rejMsg.ToolResult)
		}
	}

	// Stale compaction view referencing the interrupted receipt was invalidated.
	var staleViews int
	testutil.FailErr(t, "count compaction views", upgraded.QueryRow(`SELECT COUNT(*) FROM compaction_views WHERE session_id='fixture-session'`).Scan(&staleViews))
	if staleViews != 0 {
		t.Fatalf("stale compaction_views remaining = %d, want 0", staleViews)
	}

	// 3. Model tool feedback projection agrees.
	projected := transcript.Project(messages)
	projByID := make(map[string]api.Message, len(projected))
	for _, m := range projected {
		projByID[m.ID] = m
	}
	for _, id := range []string{"msg-int-cmd", "msg-orphan-int"} {
		content := projByID[id].Content
		if !strings.Contains(content, `"status":"interrupted"`) || strings.Contains(content, `"invoked":false`) {
			t.Fatalf("projected tool feedback for %s falsely claims invoked=false or omits status: %s", id, content)
		}
	}
	for _, id := range []string{"msg-rej-cmd", "msg-rej-write"} {
		content := projByID[id].Content
		if !strings.Contains(content, `"status":"rejected"`) || !strings.Contains(content, `"invoked":false`) {
			t.Fatalf("projected tool feedback for %s lost invoked=false: %s", id, content)
		}
	}
	var fbEnvelope struct {
		Invocation struct {
			Status  string `json:"status"`
			Invoked *bool  `json:"invoked"`
		} `json:"invocation"`
	}
	for _, part := range projByID["msg-int-cmd"].ContentParts {
		if part.Source == api.ContentSourceToolFeedback {
			testutil.FailErr(t, "decode projected feedback envelope", json.Unmarshal([]byte(part.Content), &fbEnvelope))
			if fbEnvelope.Invocation.Status != "interrupted" || fbEnvelope.Invocation.Invoked != nil {
				t.Fatalf("decoded feedback invocation for msg-int-cmd = %+v, want status=interrupted invoked=nil", fbEnvelope.Invocation)
			}
		}
	}

	// 4. Execution-state message rendered for the model agrees.
	rendered := inject.RenderExecutionStateMessage(t.Context(), promptstest.InjectRenderer(t), "fixture-session", messages, "")
	for _, want := range []string{
		"call=tc-int-cmd status=interrupted invoked=unknown",
		"call=tc-rej-cmd status=rejected invoked=false",
		"call=tc-rej-write path=\"notes.txt\" did not execute (PROGRESS_MISSING).",
	} {
		if !strings.Contains(rendered.Content, want) {
			t.Errorf("execution state missing %q:\n%s", want, rendered.Content)
		}
	}
	if strings.Contains(rendered.Content, "call=tc-int-cmd status=interrupted invoked=false") {
		t.Fatalf("execution state still claimed interrupted call never ran:\n%s", rendered.Content)
	}
}
