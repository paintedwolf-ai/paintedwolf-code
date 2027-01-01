package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/modelcall"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// A directive beside calls that only observe repairs the kept answer, on what those
// calls observed. A call with effects retires that answer, so nothing is published.
func TestADirectiveBesideToolCallsRepairsTheKeptAnswer(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	for _, tc := range []struct{ tool, want string }{
		{"read", "It retries twice [internal/retry.go:7](internal/retry.go:7)."},
		{"write", ""},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			hints := loadCoordinatorTestHintConfig(t)
			retained := activeRetained("It retries twice [gone.go:7].", 1, false, "INVEST_HANDLE_NOT_OBSERVED")
			retained.CitationRepair = true
			ledger := &midTurnLedgerStub{}
			reg := toolstest.NewRegistry()
			_ = reg.Register(tc.tool, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				ledger.records = append(ledger.records, evidence.Record{Handle: "read#1", Kind: "read", Shape: evidence.ShapeFileRegion, Path: "internal/retry.go", Body: []string{"7|retry(2)"}, LineRanges: []evidence.LineRange{{Start: 7, End: 7}}})
				return "7|retry(2)", nil
			})
			published, notices := "", 0
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Context: ContextDeps{Tools: reg},
				Tools:   ToolsDeps{PolicyCode: stockPolicyCode},
				Closeout: CloseoutDeps{
					HintConfig: hints, RejectFmt: guidance.NewStaticRejectFormatter(hints), EvidenceLedger: ledger,
					CloseoutStallState: func(context.Context, string) guidance.RetainedCloseout { return retained },
					EvaluateMidTurnNote: func(context.Context, *api.Session, *oar.GuardContext) error {
						notices++
						return nil
					},
					CloseoutTrackingDeps: CloseoutTrackingDeps{ResumeCloseoutWork: func(context.Context, string) { retained = guidance.RetainedCloseout{} }},
				},
				Projection: ProjectionDeps{
					AppendMessages:     func(context.Context, string, ...api.Message) error { return nil },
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
			carrier := api.Message{ID: "carrier", Role: api.MessageRoleAssistant, Content: "[cite: c1 => internal/retry.go:7]", ToolCalls: []api.ToolCall{call}}
			st := &promptLoopTurnState{
				coordinatorFrame: testReportFrame(), turnBatchState: turnBatchState{turnToolPlan: toolsurface.Compile([]string{tc.tool}, nil)},
				history: []api.Message{midTurnUser(), carrier}, lastAssistantID: carrier.ID,
			}
			st.stampOfferedToolNames([]tools.ToolMeta{{Name: tc.tool}})
			st.reader = testCoordinatorReader(t, st.offeredToolNames...)
			sess := &api.Session{ID: "s", WorkspacePath: t.TempDir()}
			out, err := loop.processPromptLoopAssistantTurn(t.Context(), sess, sess.ID, PromptRunInput{}, 0, 20, "implement_investigate", "inspect", st, carrier, &modelcall.Completion{ToolCalls: carrier.ToolCalls})
			testutil.FailErr(t, "process the turn", err)
			if published != tc.want || out.breakLoop != (tc.want != "") {
				t.Fatalf("published %q, want %q; outcome %+v", published, tc.want, out)
			}
			if tc.want != "" && notices != 0 {
				t.Fatalf("%d notices for a repair", notices)
			}
		})
	}
}
