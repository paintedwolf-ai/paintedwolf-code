package promptloop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/tools/toolstest"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestExecuteToolCallsInTurnHostDecoratedCycleTerminator(t *testing.T) {
	tests := []struct {
		name       string
		tool       string
		toolOutput string
	}{
		{name: "worker decision", tool: "request_decision", toolOutput: `{"status":"decision_requested"}`},
		{name: "worker completion", tool: "complete_leg", toolOutput: `{"recorded":true}`},
		{name: "ask user", tool: "ask_user", toolOutput: `{"status":"pending","phase_id":"ask-1"}`},
		{name: "wait", tool: "wait", toolOutput: `{"status":"sleeping"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reg := toolstest.NewRegistry()
			err := reg.Register(tt.tool, func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
				if tt.tool == "wait" && tctx.Effects.Out != nil {
					tctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
				}
				return tt.toolOutput, nil
			})
			testutil.FailErr(t, "register cycle terminator", err)

			enricher := guidance.NewToolOutputEnricher(&guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{
				"SPEC_POSTURE_PROGRESS": {Message: "progress {{.progress}}"},
			}}, nil, nil)
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{
					Tools: reg,
				},
				Projection: ProjectionDeps{
					AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
						return nil
					},
				},
				Tools: ToolsDeps{
					PolicyCode: stockPolicyCode,
					EnrichToolOutput: func(_ context.Context, sess *api.Session, tool string, args map[string]any, output string, _ guidance.ToolResultFacts, completion *api.ToolCompletion, _ int) (string, guidance.ToolResultFacts) {
						if tt.tool == "wait" && (completion == nil || completion.State != "parked") {
							t.Fatalf("enrichment lost parked completion: %+v", completion)
						}
						hostArgs := make(map[string]any, len(args)+1)
						for key, value := range args {
							hostArgs[key] = value
						}
						hostArgs["_pending_feedback_line"] = "pending_feedback: phase `ask-1`"
						enriched := enricher.Enrich(t.Context(), guidance.EnrichInput{
							SessionID: sess.ID,
							Session:   sess,
							Tool:      tool,
							Args:      hostArgs,
							Output:    output,
							PlanProgress: guidance.PlanProgress{
								PhaseInferred:     1,
								PhaseInferredName: "intake",
								NextAction:        "wait for input",
								ProgressChecklist: "[ ] intake",
								ChecklistHash:     "intake-1",
							},
						})
						return enriched.Output, enriched.Facts
					},
				},
			})
			sess := &api.Session{ID: "sess-" + tt.tool, Posture: api.SessionPostureSpec}
			assistantID := "assistant-1"
			calls := []api.ToolCall{{ID: "call-1", Name: tt.tool, Args: map[string]any{}}}
			history := []api.Message{{ID: assistantID, Role: api.MessageRoleAssistant, ToolCalls: calls}}

			batchResult, err := loop.Batch.executeToolCallsInTurn(
				context.Background(), sess, sess.ID, calls, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
				history, "continue", assistantID, "", nil,
			)
			breakLoop := batchResult.breakToolLoop
			testutil.FailErr(t, "execute decorated cycle terminator", err)
			if !breakLoop {
				t.Fatalf("%s result did not end the tool cycle", tt.tool)
			}
		})
	}
}

func TestExecuteToolCallsInTurnHumanApprovalEndsCycle(t *testing.T) {
	reg := toolstest.NewRegistry()
	awaiting := false
	err := reg.Register("write", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		awaiting = true
		return `{"ok":true}`, nil
	})
	testutil.FailErr(t, "register write", err)

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				return nil
			},
		},
		Control: ControlDeps{
			HumanApprovalAwaiting: func(context.Context, string) (bool, error) { return awaiting, nil },
		},
	})
	sess := &api.Session{ID: "sess-hitl"}
	assistantID := "assistant-1"
	calls := []api.ToolCall{{ID: "call-1", Name: "write", Args: map[string]any{"path": "bp.md"}}}
	history := []api.Message{{ID: assistantID, Role: api.MessageRoleAssistant, ToolCalls: calls}}

	batchResult, err := loop.Batch.executeToolCallsInTurn(
		context.Background(), sess, sess.ID, calls, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
		history, "continue", assistantID, "", nil,
	)
	breakLoop := batchResult.breakToolLoop
	testutil.FailErr(t, "execute write while awaiting approval", err)
	if !breakLoop {
		t.Fatal("landing on human_approval must end the tool cycle")
	}
}

// While it is not known whether an approval is awaited or the host holds the
// phase, the turn ends with that reason: before any call when the read fails at
// the start, and before the next call when it fails later.
func TestUnreadHoldEndsTheBatchWithItsReason(t *testing.T) {
	unread := errors.New("run cannot be read")
	for name, control := range map[string]func(read func() (bool, error)) ControlDeps{
		"approval": func(read func() (bool, error)) ControlDeps {
			return ControlDeps{HumanApprovalAwaiting: func(context.Context, string) (bool, error) { return read() }}
		},
		"host hold": func(read func() (bool, error)) ControlDeps {
			return ControlDeps{HostObligationHeld: func(context.Context, string) (bool, error) { return read() }}
		},
	} {
		for failFrom, wantRan := range map[int]int{0: 0, 1: 1} {
			t.Run(fmt.Sprintf("%s unread after %d calls", name, failFrom), func(t *testing.T) {
				ran := 0
				reg := toolstest.NewRegistry()
				testutil.FailErr(t, "register write", reg.Register("write", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
					ran++
					return `{"ok":true}`, nil
				}))
				loop := NewPromptLoopForTest(PromptLoopDeps{
					Context:    ContextDeps{Tools: reg},
					Projection: ProjectionDeps{AppendMessages: func(context.Context, string, ...api.Message) error { return nil }},
					Control: control(func() (bool, error) {
						if ran >= failFrom {
							return false, unread
						}
						return false, nil
					}),
				})
				plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: toolcontract.SurfaceAwaitHost}, 1)
				testutil.FailErr(t, "compile surface", err)
				calls := []api.ToolCall{{ID: "call-1", Name: "write", Args: map[string]any{"path": "a.md"}}, {ID: "call-2", Name: "write", Args: map[string]any{"path": "b.md"}}}
				_, err = loop.Batch.executeToolCallsInTurn(
					t.Context(), &api.Session{ID: "unread"}, "unread", calls, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "unread"}},
					[]api.Message{{ID: "assistant-1", Role: api.MessageRoleAssistant, ToolCalls: calls}}, "continue", "assistant-1", toolcontract.SurfaceAwaitHost,
					&promptLoopTurnState{turnBatchState: turnBatchState{turnToolPlan: plan}},
				)
				if !errors.Is(err, unread) || ran != wantRan {
					t.Fatalf("batch = %v after %d calls, want the failed read after %d", err, ran, wantRan)
				}
			})
		}
	}
}

// A host-held phase ends a host-opened turn at its first tool boundary.
func TestExecuteToolCallsInTurnHostObligationEndsCycle(t *testing.T) {
	var held atomic.Bool
	held.Store(true)
	if !runHostHoldBatch(t, &held, "", func() {}) {
		t.Fatal("a host-held phase must end the tool cycle")
	}
}

// The person's turn keeps its tools under the hold, so a question asked while
// the host works ends in a reply rather than a bare tool call.
func TestExecuteToolCallsInTurnAnsweringUnderHostHoldContinues(t *testing.T) {
	var held atomic.Bool
	held.Store(true)
	var ran atomic.Bool
	if runHostHoldBatch(t, &held, toolcontract.SurfaceAwaitHost, func() { ran.Store(true) }) {
		t.Fatal("an await_host turn that started under the hold must continue to the reply")
	}
	if !ran.Load() {
		t.Fatal("the await_host surface must offer the status read")
	}
}

// A batch that moves the run into a host-held phase ends, whatever its surface.
func TestExecuteToolCallsInTurnEnteringHostHoldEndsCycle(t *testing.T) {
	var held atomic.Bool
	if !runHostHoldBatch(t, &held, toolcontract.SurfaceAwaitHost, func() { held.Store(true) }) {
		t.Fatal("entering a host-held phase must end the tool cycle")
	}
}

func runHostHoldBatch(t *testing.T, held *atomic.Bool, surfaceID string, onCall func()) bool {
	t.Helper()
	reg := toolstest.NewRegistry()
	err := reg.Register("scan_list", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		onCall()
		return `{"scans":[{"status":"pending"}]}`, nil
	})
	testutil.FailErr(t, "register scan_list", err)

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				return nil
			},
		},
		Control: ControlDeps{
			HumanApprovalAwaiting: func(context.Context, string) (bool, error) { return false, nil },
			HostObligationHeld:    func(context.Context, string) (bool, error) { return held.Load(), nil },
		},
	})
	sess := &api.Session{ID: "sess-obligation"}
	assistantID := "assistant-1"
	calls := []api.ToolCall{{ID: "call-1", Name: "scan_list", Args: map[string]any{}}}
	history := []api.Message{{ID: assistantID, Role: api.MessageRoleAssistant, ToolCalls: calls}}
	var st *promptLoopTurnState
	if surfaceID != "" {
		plan, planErr := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surfaceID}, 1)
		testutil.FailErr(t, "compile "+surfaceID, planErr)
		st = &promptLoopTurnState{turnBatchState: turnBatchState{turnToolPlan: plan}}
	}

	batchResult, err := loop.Batch.executeToolCallsInTurn(
		context.Background(), sess, sess.ID, calls, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
		history, "continue", assistantID, surfaceID, st,
	)
	breakLoop := batchResult.breakToolLoop
	testutil.FailErr(t, "execute scan_list around a host hold", err)
	return breakLoop
}

func TestExecuteToolCallsInTurnWriteContinuesWhenNotAwaiting(t *testing.T) {
	reg := toolstest.NewRegistry()
	err := reg.Register("write", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return `{"ok":true}`, nil
	})
	testutil.FailErr(t, "register write", err)

	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
		},
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error {
				return nil
			},
		},
		Control: ControlDeps{
			HumanApprovalAwaiting: func(context.Context, string) (bool, error) { return false, nil },
		},
	})
	sess := &api.Session{ID: "sess-write"}
	assistantID := "assistant-1"
	calls := []api.ToolCall{{ID: "call-1", Name: "write", Args: map[string]any{"path": "bp.md"}}}
	history := []api.Message{{ID: assistantID, Role: api.MessageRoleAssistant, ToolCalls: calls}}

	batchResult, err := loop.Batch.executeToolCallsInTurn(
		context.Background(), sess, sess.ID, calls, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
		history, "continue", assistantID, "", nil,
	)
	breakLoop := batchResult.breakToolLoop
	testutil.FailErr(t, "execute write", err)
	if breakLoop {
		t.Fatal("write must not end the cycle when human approval is not awaiting")
	}
}

func TestWorkerDecisionSettlesUnattemptedCompletion(t *testing.T) {
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register decision", reg.Register("request_decision", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return `{ "status": "decision_requested" }`, nil
	}))
	completed := false
	testutil.FailErr(t, "register completion", reg.Register("complete_leg", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		completed = true
		return `{ "recorded": true }`, nil
	}))
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Context: ContextDeps{
			Tools: reg,
		},
		Projection: ProjectionDeps{
			AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
		},
	})
	calls := []api.ToolCall{{ID: "decision", Name: "request_decision"}, {ID: "completion", Name: "complete_leg"}}
	sess := &api.Session{ID: "worker", ParentSessionID: "parent"}
	history := []api.Message{{ID: "assistant", Role: api.MessageRoleAssistant, ToolCalls: calls}}
	batchResult, err := loop.Batch.executeToolCallsInTurn(t.Context(), sess, sess.ID, calls, tools.ToolContext{}, history, "implement", "assistant", "", nil)
	history = batchResult.history
	stopped := batchResult.breakToolLoop
	testutil.FailErr(t, "pause worker batch", err)
	if !stopped || completed || len(history) != 3 {
		t.Fatalf("stopped=%v completed=%v history=%+v", stopped, completed, history)
	}
	result := history[2].ToolResult
	if result == nil || result.ToolCallID != "completion" || result.Outcome != api.ToolResultOutcomeRejected || result.Invocation != nil || !strings.Contains(result.Content, "TOOL_BATCH_NOT_RUN") {
		t.Fatalf("unattempted result = %+v", result)
	}
}
