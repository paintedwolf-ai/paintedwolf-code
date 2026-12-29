package promptloop

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// gatedToolRegistry models the pre-handler policy/approval layer in front of
// DefaultRegistry.Run without bypassing RecordedInvocation's start mark.
type gatedToolRegistry struct {
	*tools.DefaultRegistry
	beforeRun func(ctx context.Context, name string, args map[string]any, tc tools.ToolContext) error
}

func (g *gatedToolRegistry) Run(ctx context.Context, name string, args map[string]any, tc tools.ToolContext) (string, error) {
	if g.beforeRun != nil {
		if err := g.beforeRun(ctx, name, args, tc); err != nil {
			return "", err
		}
	}
	return g.DefaultRegistry.Run(ctx, name, args, tc)
}

type heldRealFixture struct {
	loop     *PromptLoop
	held     *heldcall.Registry
	settled  <-chan string
	recorder *invocation.SQLRecorder
	sess     *api.Session
	budget   time.Duration
}

func newHeldRealFixture(
	t *testing.T,
	beforeRun func(context.Context, string, map[string]any, tools.ToolContext) error,
	handler tools.ToolHandler,
) *heldRealFixture {
	t.Helper()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "s1", testdbseed.DefaultProjectID)
	testdbseed.InsertSessionEntry(t, database, "asst-1", "s1", 1)
	_, seedErr := database.ExecContext(t.Context(), `
		INSERT INTO messages(id, entry_id, session_id, role, content, origin, authority, trust_tier, ord, seq, ts)
		VALUES ('asst-1', 'asst-1', 's1', 'assistant', '', 'model', 'none', 'trusted', 1, 1, '2026-01-01T00:00:01Z')`)
	testutil.FailErr(t, "seed assistant message", seedErr)
	recorder := invocation.NewSQLRecorder(database)
	settled := make(chan string, 1)
	held := heldcall.New(nil, func(_, handle string) { settled <- handle })
	t.Cleanup(func() { testutil.FailErr(t, "close held calls", held.Close(context.WithoutCancel(t.Context()))) })

	contract, ok := toolcontract.Lookup("survey_repo")
	if !ok {
		t.Fatal("missing survey_repo contract")
	}
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register survey_repo", reg.RegisterDefinition(tools.Definition{
		Meta: tools.ToolMeta{
			Name:       "survey_repo",
			ArgsSchema: map[string]any{"type": "object"},
		},
		Contract: contract,
		Handler:  handler,
	}))
	const budget = 25 * time.Millisecond
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: &gatedToolRegistry{DefaultRegistry: reg, beforeRun: beforeRun},
		},
		Tools: ToolsDeps{
			PolicyCode:     stockPolicyCode,
			Invocations:    recorder,
			HeldCalls:      held,
			HeldCallBudget: budget,
		},
	})
	return &heldRealFixture{
		loop:     loop,
		held:     held,
		settled:  settled,
		recorder: recorder,
		sess:     &api.Session{ID: "s1", ProjectID: testdbseed.DefaultProjectID},
		budget:   budget,
	}
}

func (f *heldRealFixture) invokeAndSettle(ctx context.Context) (toolInvocation, api.InvocationReceipt) {
	tc := api.ToolCall{ID: "tc1", Name: "survey_repo", Args: map[string]any{}}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{ProjectID: f.sess.ProjectID, SessionID: f.sess.ID, ToolCallID: tc.ID},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	run := f.loop.Tools.executeToolCall(ctx, f.sess, f.sess.ID, "", nil, tc, tctx, nil, 0, "asst-1", api.CoordinatorRunContext{})
	var settled toolInvocation
	var err error
	if run.reject != nil {
		settled, err = f.loop.Batch.settlePreInvokeReject(ctx, run)
		if err != nil {
			panic(err)
		}
	} else {
		settled, err = f.loop.Batch.settleToolResult(ctx, tc, tctx, api.Message{ID: "msg-1"}, run)
		if err != nil {
			panic(err)
		}
	}
	if settled.receipt == nil {
		return settled, api.InvocationReceipt{}
	}
	return settled, *settled.receipt
}

func heldHandoffResult(t *testing.T, run toolInvocation) heldcall.Result {
	t.Helper()
	var result heldcall.Result
	testutil.FailErr(t, "decode held result", json.Unmarshal([]byte(run.content), &result))
	if !result.Running || result.Handle == "" || result.Tool != "survey_repo" {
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
	release := make(chan struct{})
	releaseCall := sync.OnceFunc(func() { close(release) })
	defer releaseCall()
	f := newHeldRealFixture(t, nil, func(ctx context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return `{"results":["a.rs"]}`, nil
	})

	run, receipt := f.invokeAndSettle(t.Context())

	result := heldHandoffResult(t, run)
	if run.captures.process == nil || !run.captures.process.Running || run.captures.process.Handle != result.Handle || run.captures.ownerRef != result.Handle {
		t.Fatalf("held call did not carry its handle on the result: %+v", run.captures)
	}
	if !run.invoked || !run.succeeded() {
		t.Fatalf("a handoff is a completed call: invoked=%t succeeded=%t", run.invoked, run.succeeded())
	}
	if receipt.Status != api.InvocationStatusCompleted || !receipt.OwnerStarted || !receipt.WasInvoked() {
		t.Fatalf("receipt = %+v, want completed owner_started=true invoked=true", receipt)
	}
	if known, running := f.held.State("s1", result.Handle); !known || !running {
		t.Fatalf("held state = known:%t running:%t", known, running)
	}

	releaseCall()
	final := settledHeldResult(t, f.held, f.settled, result.Handle)
	if final.Content != `{"results":["a.rs"]}` {
		t.Fatalf("settled content = %q", final.Content)
	}
}

func TestDetachableCallInsideItsBudgetReturnsItsOwnResult(t *testing.T) {
	f := newHeldRealFixture(t, nil, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "listing", nil
	})

	run, receipt := f.invokeAndSettle(t.Context())

	if run.content != "listing" || run.captures.process != nil {
		t.Fatalf("inline result = %+v", run)
	}
	if receipt.Status != api.InvocationStatusCompleted || !receipt.OwnerStarted || !receipt.WasInvoked() {
		t.Fatalf("receipt = %+v, want completed owner_started=true invoked=true", receipt)
	}
	if f.held.HasHandles("s1") {
		t.Fatal("an inline call left a handle behind")
	}
}

func TestHeldCallSettlesWithTheOutcomeOfItsOwnResult(t *testing.T) {
	release := make(chan struct{})
	releaseCall := sync.OnceFunc(func() { close(release) })
	defer releaseCall()
	f := newHeldRealFixture(t, nil, func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		<-release
		return "", guidance.NewRefusal(policycode.SurveyGlobInvalid, "Rejected: SURVEY_GLOB_INVALID")
	})

	run, _ := f.invokeAndSettle(t.Context())
	result := heldHandoffResult(t, run)
	releaseCall()

	final := settledHeldResult(t, f.held, f.settled, result.Handle)
	if final.Outcome != api.ToolResultOutcomeRejected || len(final.Facts.Codes) != 1 || final.Facts.Codes[0] != policycode.SurveyGlobInvalid {
		t.Fatalf("settled = %+v, want the rejection and its code", final)
	}
}

func TestPreStartWaitPastBudgetDoesNotIssueHandleBeforeStartMark(t *testing.T) {
	gateEntered := make(chan struct{})
	releaseGate := make(chan struct{})
	var runs atomic.Int32
	f := newHeldRealFixture(t, func(ctx context.Context, _ string, _ map[string]any, _ tools.ToolContext) error {
		close(gateEntered)
		select {
		case <-releaseGate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		runs.Add(1)
		return "completed-after-approval", nil
	})

	type outcome struct {
		run     toolInvocation
		receipt api.InvocationReceipt
	}
	done := make(chan outcome, 1)
	go func() {
		r, rcpt := f.invokeAndSettle(t.Context())
		done <- outcome{r, rcpt}
	}()

	select {
	case <-gateEntered:
	case got := <-done:
		t.Fatalf("call returned before reaching pre-start gate: %+v", got)
	}
	// Wait past the held-call budget while still blocked before the start mark.
	wait := time.NewTimer(4 * f.budget)
	defer wait.Stop()
	select {
	case got := <-done:
		t.Fatalf("call returned early while blocked before start mark: %+v", got)
	case <-wait.C:
	}
	if f.held.HasHandles("s1") {
		t.Fatal("held handle issued before start mark was recorded")
	}

	close(releaseGate)
	got := testutil.Receive(t, "foreground completion after pre-start release", done)
	if got.run.content != "completed-after-approval" || got.run.captures.process != nil {
		t.Fatalf("run = %+v, want inline completion without handle", got.run)
	}
	if runs.Load() != 1 {
		t.Fatalf("handler runs = %d, want 1", runs.Load())
	}
	if got.receipt.Status != api.InvocationStatusCompleted || !got.receipt.OwnerStarted || !got.receipt.WasInvoked() {
		t.Fatalf("receipt = %+v, want completed owner_started=true invoked=true", got.receipt)
	}
	if f.held.HasHandles("s1") {
		t.Fatal("completed call left a handle behind")
	}
}

func TestPreStartRefusalPastBudgetEndsInForegroundWithoutHandle(t *testing.T) {
	gateEntered := make(chan struct{})
	releaseGate := make(chan struct{})
	var runs atomic.Int32
	f := newHeldRealFixture(t, func(ctx context.Context, _ string, _ map[string]any, _ tools.ToolContext) error {
		close(gateEntered)
		select {
		case <-releaseGate:
			return guidance.NewRefusal(policycode.SurveyGlobInvalid, "denied before start")
		case <-ctx.Done():
			return ctx.Err()
		}
	}, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		runs.Add(1)
		return "should-not-run", nil
	})

	type outcome struct {
		run     toolInvocation
		receipt api.InvocationReceipt
	}
	done := make(chan outcome, 1)
	go func() {
		r, rcpt := f.invokeAndSettle(t.Context())
		done <- outcome{r, rcpt}
	}()

	select {
	case <-gateEntered:
	case got := <-done:
		t.Fatalf("refused call returned before reaching pre-start gate: %+v", got)
	}
	wait := time.NewTimer(4 * f.budget)
	defer wait.Stop()
	select {
	case got := <-done:
		t.Fatalf("refused call returned early before gate release: %+v", got)
	case <-wait.C:
	}
	if f.held.HasHandles("s1") {
		t.Fatal("held handle issued during pre-start refusal wait")
	}

	close(releaseGate)
	got := testutil.Receive(t, "foreground refusal", done)
	if got.run.captures.process != nil || runs.Load() != 0 {
		t.Fatalf("refused call got handle or ran handler: process=%+v runs=%d", got.run.captures.process, runs.Load())
	}
	if got.receipt.Status != api.InvocationStatusRejected || got.receipt.OwnerStarted || !got.receipt.NotInvoked() {
		t.Fatalf("receipt = %+v, want rejected owner_started=false invoked=false", got.receipt)
	}
}

func TestPreStartCancelPastBudgetEndsInForegroundWithoutHandle(t *testing.T) {
	gateEntered := make(chan struct{})
	var runs atomic.Int32
	f := newHeldRealFixture(t, func(ctx context.Context, _ string, _ map[string]any, _ tools.ToolContext) error {
		close(gateEntered)
		<-ctx.Done()
		return ctx.Err()
	}, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		runs.Add(1)
		return "should-not-run", nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	type outcome struct {
		run     toolInvocation
		receipt api.InvocationReceipt
	}
	done := make(chan outcome, 1)
	go func() {
		r, rcpt := f.invokeAndSettle(ctx)
		done <- outcome{r, rcpt}
	}()

	select {
	case <-gateEntered:
	case got := <-done:
		t.Fatalf("canceled call returned before reaching pre-start gate: %+v", got)
	}
	wait := time.NewTimer(4 * f.budget)
	defer wait.Stop()
	select {
	case got := <-done:
		t.Fatalf("canceled call returned early before cancel: %+v", got)
	case <-wait.C:
	}
	if f.held.HasHandles("s1") {
		t.Fatal("held handle issued during pre-start cancel wait")
	}

	cancel()
	got := testutil.Receive(t, "foreground cancellation", done)
	if got.run.captures.process != nil || runs.Load() != 0 {
		t.Fatalf("canceled call got handle or ran handler: process=%+v runs=%d", got.run.captures.process, runs.Load())
	}
	if got.receipt.Status != api.InvocationStatusInterrupted || got.receipt.OwnerStarted || !got.receipt.NotInvoked() {
		t.Fatalf("receipt = %+v, want interrupted owner_started=false invoked=false", got.receipt)
	}
	if got.receipt.Failure == nil || !got.receipt.Failure.Retryable {
		t.Fatalf("canceled pre-start failure = %+v, want retryable=true", got.receipt.Failure)
	}
}
