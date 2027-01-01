package promptloop_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whether a call ran is one fact and whether its output may be delivered is
// another: a call that was cut off settles as interrupted whatever becomes of
// its output, and its answer states both.
func TestRefusedOutputLeavesAnInterruptedCallInterrupted(t *testing.T) {
	const partial = "partial-output-line"
	refusal := func() *guidance.Refusal {
		return guidance.NewRefusal(policycode.ToolArgsInvalid, "the output was withheld")
	}
	stoppedCommand := func(tc tools.ToolContext) {
		tc.Effects.Out.CommandProgram = &api.CommandProgramReceipt{
			ID: "program", ParentReceiptID: tc.Invocation.ID, State: api.CommandProgramStateInterrupted, StopCode: policycode.ToolOwnerInterrupted.String(),
		}
	}
	for _, way := range []struct {
		name   string
		output string
		err    error
		work   func(tools.ToolContext)
		deps   func(*promptloop.PromptLoopDeps)
		reason policycode.Code
	}{
		{
			name: "output too large to keep", output: strings.Repeat(partial+"\n", settings.DefaultSessionLimits().MaxToolResultBytes/len(partial)+1),
			err: context.Canceled, reason: policycode.ToolOutputSpillUnavailable,
		},
		{
			name: "stopped command's output too large to keep", output: strings.Repeat(partial+"\n", settings.DefaultSessionLimits().MaxToolResultBytes/len(partial)+1),
			work: stoppedCommand, reason: policycode.ToolOutputSpillUnavailable,
		},
		{
			name: "content policy blocks the output", output: partial, err: context.Canceled, reason: policycode.ToolArgsInvalid,
			deps: func(deps *promptloop.PromptLoopDeps) {
				deps.Closeout.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, anchor string, _ oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
					return refusal(), anchor == oar.AnchorContentToolResult
				}
			},
		},
		{
			name: "tool policy replaces the output", output: partial, err: context.Canceled, reason: policycode.ToolArgsInvalid,
			deps: func(deps *promptloop.PromptLoopDeps) {
				deps.Tools.EnrichToolOutput = func(context.Context, *api.Session, string, map[string]any, string, guidance.ToolResultFacts, *api.ToolCompletion, int) (string, guidance.ToolResultFacts) {
					facts := refusal().Facts.WithOutcome(api.ToolResultOutcomeRejected)
					facts.ContentReplaced = true
					return refusal().Body, facts
				}
			},
		},
		{
			name: "stopped command's output could not be screened", reason: policycode.CommandOutputScreenLimit,
			work: func(tc tools.ToolContext) {
				stoppedCommand(tc)
				tc.Effects.Out.CommandDeliveryReject = &toolrejection.ToolReject{Code: policycode.CommandOutputScreenLimit, Data: map[string]any{"maximum": 8}}
			},
		},
	} {
		t.Run(way.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "interrupted-output.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			recorder, sessions := invocation.NewSQLRecorder(database), store.NewSQL(database)
			sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)

			reg := toolstest.NewRegistry()
			testutil.FailErr(t, "register write", reg.Register("write", func(_ context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
				if way.work != nil {
					way.work(tc)
				}
				return way.output, way.err
			}))
			deps := promptloop.StoreDeps(sessions)
			deps.Context.Limits = loopTestLimits(2)
			deps.Context.Tools = reg
			deps.Tools.Invocations = recorder
			deps.Model.LLM = llm.NewMockProvider(&llm.MockConfig{Responses: mockToolThenDone("run tool", []llm.MockToolCall{
				{ID: "call", Name: "write", Args: map[string]any{"path": "a.txt", "content": "hello"}},
			})})
			if way.deps != nil {
				way.deps(&deps)
			}
			_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
				SessionID: sess.ID, Session: sess, History: userHistory("run tool"), ProfileID: "implement",
			})
			testutil.FailErr(t, "run turn", err)

			receipts, err := recorder.ListSession(t.Context(), sess.ID)
			testutil.FailErr(t, "list receipts", err)
			if len(receipts) != 1 {
				t.Fatalf("receipts = %d, want 1", len(receipts))
			}
			rec := receipts[0]
			if rec.Status != api.InvocationStatusInterrupted || rec.Invoked != nil || rec.Failure == nil ||
				rec.Failure.Code != policycode.ToolOwnerInterrupted.String() || rec.Failure.Retryable {
				t.Fatalf("receipt = %+v (failure %+v), want interrupted with the run unknown", rec, rec.Failure)
			}
			result := onlyToolResult(t, sessions, sess.ID)
			if result.Outcome != api.ToolResultOutcomeError || result.PrimaryCode() != policycode.ToolOwnerInterrupted.String() {
				t.Fatalf("result = %s %v, want the interruption first", result.Outcome, result.Codes)
			}
			if !slices.Contains(result.Codes, way.reason.String()) {
				t.Fatalf("codes = %v, want %s beside the interruption", result.Codes, way.reason)
			}
			said := way.reason.String()
			if way.reason == policycode.ToolArgsInvalid {
				said = refusal().Body
			}
			for _, want := range []string{policycode.ToolOwnerInterrupted.String(), said} {
				if !strings.Contains(result.Content, want) {
					t.Fatalf("the answer lacks %q:\n%s", want, result.Content)
				}
			}
			if strings.Contains(result.Content, partial) {
				t.Fatalf("refused output was delivered: %.200s", result.Content)
			}
			if len(result.Feedback) == 0 || result.Feedback[0].Details["call_run_unknown"] != true {
				t.Fatalf("feedback = %+v, want the run unknown", result.Feedback)
			}
		})
	}
}

func onlyToolResult(t *testing.T, sessions *store.Repositories, sessionID string) *api.ToolResult {
	t.Helper()
	messages, err := sessions.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "read messages", err)
	var found *api.ToolResult
	for _, msg := range messages {
		if msg.ToolResult == nil {
			continue
		}
		if found != nil {
			t.Fatal("more than one tool result")
		}
		found = msg.ToolResult
	}
	if found == nil {
		t.Fatal("no tool result")
	}
	return found
}
