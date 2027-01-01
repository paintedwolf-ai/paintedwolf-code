package promptloop

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExecuteToolCallsInTurnRunsFullSerialTaskBatch(t *testing.T) {
	var assertCalls int32
	var taskCalls int32
	reg := toolstest.NewRegistry()
	_ = reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		atomic.AddInt32(&taskCalls, 1)
		n := atomic.LoadInt32(&taskCalls)
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: fmt.Sprintf("job-%d", n)}
		}
		return fmt.Sprintf(`{"job_id":"job-%d","status":"enqueued"}`, n), nil
	})
	_ = reg.Register("wait", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
		}
		return `{"status":"sleeping","wake_at":"2099-01-01T00:00:00Z"}`, nil
	})

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
		},
		Control: ControlDeps{
			AssertRunnable: func(_ context.Context, _ string) error {
				n := atomic.AddInt32(&assertCalls, 1)
				if n > 1 {
					return fmt.Errorf("not runnable after first task enqueue")
				}
				return nil
			},
		},
	})
	sess := &api.Session{ID: "sess-1", Posture: api.SessionPostureBuild}
	assistantID := "asst-1"
	history := []api.Message{{
		ID:   assistantID,
		Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{
			{ID: "tc1", Name: "task", Args: taskArgsWithScope("a", "src/a/**")},
			{ID: "tc2", Name: "task", Args: taskArgsWithScope("b", "src/b/**")},
			{ID: "tc3", Name: "task", Args: taskArgsWithScope("c", "src/c/**")},
			{ID: "tc4", Name: "wait", Args: map[string]any{"timeout_ms": 60_000}},
		},
	}}
	var appended []api.Message
	loop.Projection.Deps.AppendMessages = func(_ context.Context, _ string, msgs ...api.Message) error {
		appended = append(appended, msgs...)
		return nil
	}

	batchResult, err := loop.Batch.executeToolCallsInTurn(
		context.Background(),
		sess,
		sess.ID,
		history[0].ToolCalls,
		tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID},
		},
		history,
		"dispatch",
		assistantID,
		"",
		nil,
	)
	history = batchResult.history
	turnTools := batchResult.turnTools
	taskCount := batchResult.taskEnqueuedThisTurn
	breakLoop := batchResult.breakToolLoop
	testutil.FailErr(t, "executeToolCallsInTurn", err)
	if taskCount != 3 {
		t.Fatalf("taskCount=%d want 3", taskCount)
	}
	if !breakLoop {
		t.Fatal("expected wait() to end tool batch")
	}
	if got := atomic.LoadInt32(&taskCalls); got != 3 {
		t.Fatalf("task invocations = %d want 3", got)
	}
	if len(turnTools) != 4 || turnTools[3] != "wait" {
		t.Fatalf("turnTools = %v want 3 tasks then wait", turnTools)
	}
	toolResults := 0
	for _, msg := range appended {
		if msg.Role == api.MessageRoleTool {
			toolResults++
		}
	}
	if toolResults != 4 {
		t.Fatalf("tool results appended = %d want 4 (one per call)", toolResults)
	}
	if len(history) < 5 {
		t.Fatalf("history len = %d want assistant + 4 tool rows", len(history))
	}
	// Mutate original input args (including nested scope) to prove persisted snapshots are independent.
	for _, tc := range history[0].ToolCalls[:3] {
		tc.Args["prompt"] = "mutated"
		scope := tc.Args["scope"].(map[string]any)
		scope["paths"].([]any)[0] = "mutated/**"
		scope["paths"] = []any{"mutated/**"}
	}
	wantByCall := map[string]string{
		"tc1": "src/a/**",
		"tc2": "src/b/**",
		"tc3": "src/c/**",
	}
	seenCalls := map[string]bool{}
	for _, msg := range appended {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil || msg.ToolResult.Tool != "task" {
			continue
		}
		if msg.ToolResult.AssistantMessageID != assistantID {
			t.Fatalf("task %q assistant_message_id = %q, want %q", msg.ToolResult.ToolCallID, msg.ToolResult.AssistantMessageID, assistantID)
		}
		wantPath, ok := wantByCall[msg.ToolResult.ToolCallID]
		if !ok {
			t.Fatalf("unexpected task call_id %q", msg.ToolResult.ToolCallID)
		}
		if seenCalls[msg.ToolResult.ToolCallID] {
			t.Fatalf("duplicate task call_id %q", msg.ToolResult.ToolCallID)
		}
		seenCalls[msg.ToolResult.ToolCallID] = true
		scope, _ := msg.ToolResult.ToolArgs["scope"].(map[string]any)
		paths, _ := scope["paths"].([]any)
		if !slices.Equal(paths, []any{wantPath}) {
			t.Fatalf("task %q persisted scope.paths = %v, want [%q]", msg.ToolResult.ToolCallID, paths, wantPath)
		}
	}
	if len(seenCalls) != 3 {
		t.Fatalf("persisted distinct task results = %v, want tc1, tc2, tc3", seenCalls)
	}
}

// Settlement must wait for fresh repo-change evidence before stamping a source revision.
func TestCompleteLegSettleToolResultFailsClosedOnWatcherLag(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	repochangetest.Watch(t, root)
	repochangetest.Acquire(t)

	gatePath := filepath.Join(root, "gate.go")
	testutil.FailErr(t, "write initial gate.go", os.WriteFile(gatePath, []byte("package gate\n\nfunc V() bool { return true }\n"), 0o600))

	ledger := sourceledger.New(testdbfixture.Open(t, "store.db"), t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { _ = ledger.Snapshots.Close() })

	initRev, initRoot := sourceledger.SettledVerificationState(ctx, ledger.Inventory, root)
	if initRev == "" || initRoot == "" {
		t.Fatalf("initial SettledVerificationState empty: rev=%q root=%q", initRev, initRoot)
	}

	batch := &toolBatch{Tools: &toolInvocations{Deps: ToolsDeps{SealWorkerReport: func(_ context.Context, jobID, revision, rootDigest string) error {
		if jobID != "job" || revision != "" || rootDigest != "" {
			t.Errorf("sealed the delivery of %q with rev=%q root=%q", jobID, revision, rootDigest)
		}
		return nil
	}}}}
	tc := api.ToolCall{ID: "call-complete-leg", Name: "complete_leg"}
	toolCtx := tools.ToolContext{
		Source: tools.InvocationSource{WorkerBranchRoot: root, Observations: ledger.Inventory},
	}
	msg := api.Message{ID: "msg-complete-leg"}

	entered, release := repochangetest.HoldDeliverySynced(t, root)

	testutil.FailErr(t, "external edit gate.go", os.WriteFile(gatePath, []byte("package gate\n\nfunc V() bool { return false }\n"), 0o600))
	repochange.NotifyWorktreeDebounced(ctx, root, []string{"gate.go"}, repochange.SourceWatcher)
	repochangetest.AwaitDeliveryHeld(t, entered, release)

	settledLag, err := batch.settleToolResult(ctx, tc, toolCtx, msg, toolInvocation{invoked: true, captures: toolCaptures{workerReport: &api.WorkerReportAcceptance{WorkerID: "job"}}})
	testutil.FailErr(t, "settleToolResult during lag", err)
	if settledLag.sourceRevision != "" || settledLag.sourceRootDigest != "" {
		t.Fatalf("complete_leg stamped revision during watcher lag: rev=%q root=%q (init=%q)",
			settledLag.sourceRevision, settledLag.sourceRootDigest, initRev)
	}

	release()
	settledAfter, err := batch.settleToolResult(ctx, tc, toolCtx, msg, toolInvocation{invoked: true})
	testutil.FailErr(t, "settleToolResult after flush", err)
	if settledAfter.sourceRevision == "" || settledAfter.sourceRevision == initRev || settledAfter.sourceRootDigest != initRoot {
		t.Fatalf("complete_leg after watcher flush = (rev=%q root=%q), want new revision on %q",
			settledAfter.sourceRevision, settledAfter.sourceRootDigest, initRoot)
	}
}

// Parallel results finish out of call order; the history the next request
// sees must be the history a reload reads, including the evidence sample.
func TestParallelBatchLiveHistoryMatchesReload(t *testing.T) {
	ctx := t.Context()
	mem := storetest.New(t, testdbseed.DefaultProjectID)
	deps := StoreDeps(mem)
	deps.Tools.CommitEvidenceToolResult = func(ctx context.Context, sessionID string, sess *api.Session, toolName string, args map[string]any, output evidence.ToolOutput, artifactID string, check evidence.DeliveryCheck) (string, string, error) {
		return mem.Evidence.CommitEvidenceToolOutput(ctx, sessionID, sess.WorkspacePath, toolName, args, output, artifactID, check)
	}
	loop := NewPromptLoopForTest(deps)
	sess, err := mem.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	prompt := api.Message{ID: "prompt", Role: api.MessageRoleUser, Content: "survey"}
	testutil.FailErr(t, "append prompt", mem.Transcript.AppendMessages(ctx, sess.ID, prompt))

	paths := []string{"a.go", "b.go", "c.go"}
	calls := make([]api.ToolCall, len(paths))
	outcomes := make([]toolCallOutcome, len(paths))
	for i, path := range paths {
		calls[i] = api.ToolCall{ID: "call-" + path, Name: "read", Args: map[string]any{"path": path}}
		outcomes[i] = toolCallOutcome{
			index: i, toolName: "read", toolArgs: calls[i].Args, handleEligible: true,
			toolMsg: api.Message{ID: "result-" + path, Role: api.MessageRoleTool, Content: "contents of " + path,
				ToolResult: &api.ToolResult{ToolCallID: calls[i].ID, Tool: "read", Content: "contents of " + path, Outcome: api.ToolResultOutcomeCompleted}},
		}
	}
	last := time.Now().UTC()
	commit := newParallelBatchCommit([]api.Message{prompt}, calls, &last, nil, 0, &promptLoopTurnState{}, sess, sess.ID)
	// The last call finishes first.
	for i := len(outcomes) - 1; i >= 0; i-- {
		loop.Batch.appendParallelResult(ctx, commit, &outcomes[i])
	}
	testutil.FailErr(t, "finish batch", loop.Batch.finishParallelToolOutcomes(ctx, commit, outcomes))

	reloaded, err := mem.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "reload", err)
	ids := func(history []api.Message) []string {
		out := make([]string, len(history))
		for i, msg := range history {
			out[i] = msg.ID
		}
		return out
	}
	if live, stored := ids(commit.history), ids(reloaded); !slices.Equal(live, stored) {
		t.Fatalf("live history %v, reload %v", live, stored)
	}
	if sample := guidance.IntentWindowHandles(reloaded, len(paths)); len(sample) != len(paths) {
		t.Fatalf("evidence sample %v, want one handle per read", sample)
	}
	for limit := 1; limit <= len(paths); limit++ {
		if live, stored := guidance.IntentWindowHandles(commit.history, limit), guidance.IntentWindowHandles(reloaded, limit); !slices.Equal(live, stored) {
			t.Fatalf("evidence sample of %d: live %v, reload %v", limit, live, stored)
		}
	}
}

func TestTurnCancellationDoesNotReplaceOwnerOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure *api.InvocationFailure
		program *api.CommandProgramReceipt
		want    api.InvocationStatus
	}{
		{"finished", nil, nil, api.InvocationStatusCompleted},
		{"failed", &api.InvocationFailure{Code: policycode.ToolOwnerFailed.String()}, nil, api.InvocationStatusError},
		{"interrupted", &api.InvocationFailure{Code: policycode.ToolOwnerInterrupted.String()}, nil, api.InvocationStatusInterrupted},
		{"program stopped", nil, &api.CommandProgramReceipt{State: api.CommandProgramStateInterrupted}, api.InvocationStatusInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := newArgValidationLedger()
			batch := &toolBatch{Tools: &toolInvocations{Deps: ToolsDeps{Invocations: ledger}}}
			receipt, err := ledger.Begin(t.Context(), invocation.Start{ToolName: "command"})
			testutil.FailErr(t, "open call", err)
			run := toolInvocation{receipt: receipt, invoked: true, failure: tc.failure}
			run.captures.commandProgram = tc.program
			if tc.want == api.InvocationStatusInterrupted {
				var ran *bool
				if tc.program == nil {
					ran = new(true)
				}
				run.noteInterruption(ran, invocation.InterruptedCallFacts("command", ran))
			}
			run.facts.Outcome = api.ToolResultOutcomeCompleted
			if tc.failure != nil {
				run.facts.Outcome = api.ToolResultOutcomeError
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			settled, err := batch.settleToolResult(ctx, api.ToolCall{Name: "command"}, tools.ToolContext{}, api.Message{ID: "result"}, run)
			testutil.FailErr(t, "settle after cancellation", err)
			got := settled.receipt
			if got.Status != tc.want || got.WasInvoked() == (tc.program != nil) || (got.Failure == nil) != (tc.want == api.InvocationStatusCompleted) {
				t.Fatalf("settlement = %+v, want %v with owner failure %v", got, tc.want, tc.failure)
			}
			if tc.want == api.InvocationStatusInterrupted && got.Failure.Code != policycode.ToolOwnerInterrupted.String() {
				t.Fatalf("lost interruption cause: %+v", got.Failure)
			}
		})
	}
}
