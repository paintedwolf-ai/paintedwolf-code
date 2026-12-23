package promptloop

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func heldTestLoop(held *heldcall.Registry) *PromptLoop {
	return NewPromptLoopForTest(PromptLoopDeps{
		Tools: ToolsDeps{
			PolicyCode:     stockPolicyCode,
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
	held := heldcall.New(nil, func(_, handle string) { settled <- handle }, processruns.Discard)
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
	held := heldcall.New(nil, nil, processruns.Discard)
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
			facts:   guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeRejected}.WithCode(policycode.SurveyGlobInvalid),
		}
	})
	result := heldHandoffResult(t, runHeldTestCall(heldTestLoop(held), call))
	releaseCall()

	final := settledHeldResult(t, held, settled, result.Handle)
	if final.Outcome != api.ToolResultOutcomeRejected || len(final.Facts.Codes) != 1 || final.Facts.Codes[0] != policycode.SurveyGlobInvalid {
		t.Fatalf("settled = %+v, want the rejection and its code", final)
	}
}

// Only a call that was held and completed leaves a recorded result, and the
// result is recorded before the call is reported as settled.
func TestHeldCallRecordsItsCompletedResult(t *testing.T) {
	for _, tc := range []struct {
		name   string
		held   bool
		facts  guidance.ToolResultFacts
		stored int
	}{
		{name: "held", held: true, stored: 1},
		{name: "inside its budget"},
		{name: "refused", held: true, facts: guidance.ToolResultFacts{Outcome: api.ToolResultOutcomeRejected}.WithCode(policycode.SurveyGlobInvalid)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			held, settled := heldTestRegistry(t)
			var recorded []string
			loop := heldTestLoop(held)
			loop.Batch.Tools.Deps.CommitHeldToolResult = func(ctx context.Context, sess *api.Session, heldCall, tool string, _ map[string]any, content string) error {
				testutil.FailErr(t, "recording context", ctx.Err())
				recorded = append(recorded, sess.ID+" "+heldCall+" "+tool+" "+content)
				return nil
			}
			release := make(chan struct{})
			call := heldTestCall(func(context.Context) toolInvocation {
				if tc.held {
					<-release
				}
				return toolInvocation{content: "listing", invoked: true, facts: tc.facts}
			})
			run := runHeldTestCall(loop, call)
			close(release)
			if !tc.held {
				if len(recorded) != 0 {
					t.Fatalf("an inline call recorded %q", recorded)
				}
				return
			}
			handle := heldHandoffResult(t, run).Handle
			settledHeldResult(t, held, settled, handle)
			if len(recorded) != tc.stored || tc.stored == 1 && recorded[0] != "s1 "+handle+" find listing" {
				t.Errorf("recorded %q, want %d", recorded, tc.stored)
			}
		})
	}
}
