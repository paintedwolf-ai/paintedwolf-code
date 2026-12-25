package promptloop_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/eval/episode"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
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
					rec := receipts[0]
					ev := &episode.Evidence{Sessions: []episode.Session{{ID: sess.ID, Invocations: receipts}}}
					ops, err := ev.ReadOperations(t.Context(), recorder)
					testutil.FailErr(t, "read operations", err)
					if len(ops) != 1 {
						t.Fatalf("ops = %d, want 1", len(ops))
					}

					switch stage {
					case "before_start":
						if handlerCalls.Load() != 0 {
							t.Fatalf("handler ran %d times despite interruption before start", handlerCalls.Load())
						}
						if rec.OwnerStarted || !rec.NotInvoked() {
							t.Fatalf("before_start receipt = %+v, want owner_started=false invoked=false", rec)
						}
						if rec.Status != api.InvocationStatusInterrupted || rec.Failure == nil || rec.Failure.Code != policycode.ToolOwnerInterrupted.String() || !rec.Failure.Retryable {
							t.Fatalf("before_start receipt = %+v, want interrupted TOOL_OWNER_INTERRUPTED retryable=true", rec)
						}
						if ops[0].EffectState != episode.EffectsNone {
							t.Fatalf("before_start EffectState = %q, want %q", ops[0].EffectState, episode.EffectsNone)
						}
					case "during_work":
						if handlerCalls.Load() != 1 {
							t.Fatalf("handler ran %d times, want 1", handlerCalls.Load())
						}
						wantRetryable := contract.Recovery() == toolcontract.RecoveryNone
						if rec.Status != api.InvocationStatusInterrupted || !rec.OwnerStarted || !rec.InvokedUnknown() {
							t.Fatalf("during_work receipt = %+v, want interrupted owner_started=true invoked=unknown", rec)
						}
						if rec.Failure == nil || rec.Failure.Retryable != wantRetryable {
							t.Fatalf("during_work failure = %+v, want retryable=%v", rec.Failure, wantRetryable)
						}
						if ops[0].EffectState != episode.EffectsUnknown {
							t.Fatalf("during_work EffectState = %q, want %q", ops[0].EffectState, episode.EffectsUnknown)
						}
					case "after_work":
						if handlerCalls.Load() != 1 {
							t.Fatalf("handler ran %d times, want 1", handlerCalls.Load())
						}
						if rec.Status != api.InvocationStatusCompleted || !rec.OwnerStarted || !rec.WasInvoked() || rec.Failure != nil {
							t.Fatalf("after_work receipt = %+v, want completed owner_started=true invoked=true", rec)
						}
						if ops[0].EffectState != episode.EffectsKnown {
							t.Fatalf("after_work EffectState = %q, want %q", ops[0].EffectState, episode.EffectsKnown)
						}
					}
				})
			}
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
