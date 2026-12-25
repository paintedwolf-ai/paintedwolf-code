package promptloop

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCanceledToolRunKeepsInterruptionFactsAndOutput(t *testing.T) {
	for _, tool := range []string{"read", "command", "http_request"} {
		t.Run(tool, func(t *testing.T) {
			contract, ok := toolcontract.Lookup(tool)
			if !ok {
				t.Fatalf("missing contract for %s", tool)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			loop := NewPromptLoopForTest(PromptLoopDeps{})
			run := loop.Tools.finalizeToolRun(ctx, &api.Session{ID: "session"}, completedToolRun{
				sessionID: "session", call: api.ToolCall{ID: "call", Name: tool}, contract: contract,
				toolCtx: tools.ToolContext{
					Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{OwnerInvoked: true}},
				},
				output: "partial output", runErr: fmt.Errorf("waiting for result: %w", context.Canceled), startedAt: time.Now(),
			})
			wantRetryable := contract.Recovery() == toolcontract.RecoveryNone
			if run.reject != nil || run.failure == nil || run.failure.Code != policycode.ToolOwnerInterrupted.String() ||
				run.failure.Class != "interrupted" || run.failure.Retryable != wantRetryable || run.invoked || !run.invokedUnknown ||
				run.facts.Resolution() != api.ToolResultOutcomeError || run.facts.PrimaryCode().String() != policycode.ToolOwnerInterrupted.String() {
				t.Fatalf("canceled result lost interruption: failure=%+v invoked=%v unknown=%v facts=%+v", run.failure, run.invoked, run.invokedUnknown, run.facts)
			}
			if run.content != "partial output\nwaiting for result: context canceled" {
				t.Fatalf("result lost partial output: %q", run.content)
			}
		})
	}
}

func TestStopAfterHandlerReturnedKeepsKnownInvoked(t *testing.T) {
	for _, tool := range []string{"read", "write"} {
		t.Run(tool, func(t *testing.T) {
			contract, ok := toolcontract.Lookup(tool)
			if !ok {
				t.Fatalf("missing contract for %s", tool)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			loop := NewPromptLoopForTest(PromptLoopDeps{})
			settled, err := loop.Batch.settleToolResult(ctx, api.ToolCall{ID: "call-1", Name: tool}, tools.ToolContext{}, api.Message{ID: "msg-1"}, toolInvocation{
				invoked: true, contract: contract,
			})
			if err != nil {
				t.Fatalf("settleToolResult error: %v", err)
			}
			wantRetryable := contract.Recovery() == toolcontract.RecoveryNone
			if !settled.invoked || settled.invokedUnknown {
				t.Fatalf("stop after return turned known invoked into unknown: invoked=%v unknown=%v", settled.invoked, settled.invokedUnknown)
			}
			if settled.failure == nil || settled.failure.Code != policycode.ToolOwnerInterrupted.String() || settled.failure.Retryable != wantRetryable {
				t.Fatalf("failure = %+v, want TOOL_OWNER_INTERRUPTED retryable=%v", settled.failure, wantRetryable)
			}
		})
	}
}
