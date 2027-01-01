package promptloop

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// A directive beside calls that only observe repairs the kept answer, on what those
// calls observed and however the batch ends. A call with effects retires that answer,
// so nothing is published and the model is told. A run that stopped
// publishes nothing, and a command it never started retires nothing. Words beside it stay an update.
func TestADirectiveBesideToolCallsRepairsTheKeptAnswer(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	errStillOpen := errors.New("still open")
	const repaired = "It retries twice [internal/retry.go:7](internal/retry.go#L7)."
	for _, tc := range []struct {
		name, tool, beside, want string
		awaiting, lastBlock      bool
		notices                  int
		refuse, stopped          error
	}{
		{name: "read", tool: "read", want: repaired},
		{name: "words beside it", tool: "read", beside: "Checking the retry code.\n\n- ", want: repaired},
		{name: "a batch that ends the cycle", tool: "read", awaiting: true, want: repaired},
		{name: "a repair still open when the batch ends the cycle", tool: "read", awaiting: true, refuse: errStillOpen},
		{name: "a repair exhausted when the batch ends the cycle", tool: "read", awaiting: true, refuse: guidance.ErrCloseoutStopped},
		{name: "a refused question that ends the run", tool: "ask_user", lastBlock: true, want: repaired},
		{name: "a read in a stopped run", tool: "read", stopped: errors.New("run stopped")},
		{name: "a command in a stopped run", tool: "command", stopped: errors.New("run stopped")},
		{name: "a write in a stopped run", tool: "write", stopped: errors.New("run stopped")},
		{name: "a command with effects", tool: "command", notices: 1},
		{name: "write", tool: "write", beside: "Changing the retry count.\n\n- ", notices: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hints := loadCoordinatorTestHintConfig(t)
			retained := activeRetained("It retries twice [gone.go:7].", 1, false, "INVEST_HANDLE_NOT_OBSERVED")
			retained.CitationRepair = true
			ledger := &midTurnLedgerStub{}
			if tc.lastBlock {
				// The question is refused, so the source was read before it.
				ledger.records = append(ledger.records, retryRead())
			}
			awaiting := false
			reg := toolstest.NewRegistry()
			_ = reg.Register(tc.tool, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				ledger.records = append(ledger.records, retryRead())
				awaiting = tc.awaiting
				return "7|retry(2)", nil
			})
			published, notices := "", 0
			var updates []string
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{Tools: reg},
				Tools:   ToolsDeps{PolicyCode: stockPolicyCode},
				Control: ControlDeps{
					HumanApprovalAwaiting: func(context.Context, string) (bool, error) { return awaiting, nil },
					AssertRunnable:        func(context.Context, string) error { return tc.stopped },
				},
				Closeout: CloseoutDeps{
					HintConfig: hints, RejectFmt: guidance.NewStaticRejectFormatter(hints), EvidenceLedger: ledger,
					CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout { return retained },
					EvaluateMidTurnNote: func(_ context.Context, _ *api.Session, gc *oar.GuardContext) error {
						if gc.Session.MidTurnRepairMoot {
							notices++
						}
						return nil
					},
					CloseoutTrackingDeps: CloseoutTrackingDeps{
						ResumeCloseoutWork: func(context.Context, string) { retained = guidance.RetainedCloseout{} },
						BeforeFinishNoToolTurn: func(context.Context, *api.Session, []api.Message, string, guidance.CloseoutDraft, string, bool, []string, bool) (*guidance.Refusal, bool) {
							if tc.refuse == nil {
								return nil, false
							}
							return guidance.NewRefusal(policycode.InvestHandleNotObserved, "c1 is open").WithCause(tc.refuse), true
						},
					},
				},
				Projection: ProjectionDeps{
					AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
						for _, msg := range msgs {
							if api.IsAgentNoteMessage(msg) {
								updates = append(updates, msg.Content)
							}
						}
						return nil
					},
					AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
					UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
						if msg.Grounding != nil {
							published = msg.Content
						}
						return nil
					},
				},
			})
			call := api.ToolCall{ID: "c", Name: tc.tool, Args: map[string]any{"path": "internal/retry.go"}}
			carrier := api.Message{ID: "carrier", Role: api.MessageRoleAssistant, Content: tc.beside + "[cite: c1 => internal/retry.go:7]", ToolCalls: []api.ToolCall{call}}
			st := &promptLoopTurnState{
				coordinatorFrame: testReportFrame(), turnBatchState: turnBatchState{turnToolPlan: toolsurface.Compile([]string{tc.tool}, nil)},
				history: []api.Message{midTurnUser(), carrier}, lastAssistantID: carrier.ID, citationRepair: true,
			}
			st.stampOfferedToolNames([]tools.ToolMeta{{Name: tc.tool}})
			st.reader = testCoordinatorReader(t, st.offeredToolNames...)
			if tc.lastBlock {
				st.blockedBatchesThisStreak = BlockedLoopAbsoluteCap - 1
			}
			sess := &api.Session{ID: "s", WorkspacePath: t.TempDir()}
			out, err := loop.processPromptLoopAssistantTurn(t.Context(), sess, sess.ID, PromptRunInput{}, 0, 20, "implement_investigate", "inspect", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
			testutil.FailErr(t, "process the turn", err)
			if published != tc.want || out.breakLoop != (tc.want != "" || tc.awaiting || tc.stopped != nil) {
				t.Fatalf("published %q, want %q; outcome %+v", published, tc.want, out)
			}
			if tc.refuse != nil && (out.exit != loopExitToolBoundary || st.lastAssistantID != carrier.ID || !retained.Active) {
				t.Fatalf("exit %v on %q, kept answer %+v", out.exit, st.lastAssistantID, retained)
			}
			if tc.stopped != nil && (out.exit != loopExitToolBoundary || st.lastAssistantID != carrier.ID || retained.Active != (tc.tool != "write")) {
				t.Fatalf("exit %v on %q, kept answer %+v", out.exit, st.lastAssistantID, retained)
			}
			if notices != tc.notices {
				t.Fatalf("%d notices, want %d", notices, tc.notices)
			}
			if words, _, _ := strings.Cut(tc.beside, "\n"); strings.Join(updates, "") != words {
				t.Fatalf("updates = %q, want %q", updates, words)
			}
		})
	}
}

func retryRead() evidence.Record {
	return evidence.Record{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "internal/retry.go", Body: []string{"7|retry(2)"}, LineRanges: []evidence.LineRange{{Start: 7, End: 7}}}
}
