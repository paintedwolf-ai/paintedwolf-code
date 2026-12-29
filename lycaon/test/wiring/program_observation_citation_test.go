package wiring

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestProgramEvidenceQuotesOnlyDeliveredText(t *testing.T) {
	for _, tc := range []struct {
		tool, body, quote string
	}{
		{"command_output", `{"handle":"job-1","cursor":"0","next_cursor":"1","chunks":[{"cursor":1,"stream":"stdout","text":"the background pipeline printed this line"}],"running":false,"exit_code":0}`, "the background pipeline printed this line"},
		{"command_stop", `{"handle":"job-1","stop_requested":true,"running":false,"exit_code":130,"termination_reason":"stopped_by_agent"}`, "stopped_by_agent"},
		{"verify", `{"program_id":"program-test","state":"completed","status":0,"stdout":"the selected tests passed","stderr":""}`, "the selected tests passed"},
		{"command", `{"program_id":"program-test","state":"completed","status":0,"stdout":"the command read the source fixture","stderr":""}`, "the command read the source fixture"},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			h := BuildForTest(t)
			sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, t.TempDir())
			testutil.FailErr(t, "create session", err)
			status := 0
			invocation := &wire.InvocationReceipt{ID: "invocation", Tool: tc.tool, ToolCallID: "call", Invoked: wire.InvocationInvokedPtr(true)}
			receipt := &wire.CommandProgramReceipt{ID: "program-test", ParentReceiptID: invocation.ID, State: "completed", StatusCode: &status}
			handle, err := h.Store.Evidence.CommitProgramObservation(t.Context(), sess.ID, tc.tool, receipt, tc.body)
			testutil.FailErr(t, "store program evidence", err)
			ledger, err := h.Store.Evidence.LoadLedger(t.Context(), sess.ID)
			testutil.FailErr(t, "load program evidence", err)

			rows := transcript.Project([]wire.Message{{
				ID: "result", Role: wire.MessageRoleTool, Origin: wire.MessageOriginTool,
				Content: "[" + handle + "]\n" + tc.body, EvidenceHandles: []string{handle},
				ToolResult: &wire.ToolResult{Tool: tc.tool, ToolCallID: invocation.ToolCallID, Outcome: wire.ToolResultOutcomeCompleted,
					Invocation: invocation, CommandProgram: receipt},
			}})
			var delivered string
			for _, row := range rows {
				if row.Role == wire.MessageRoleTool {
					delivered = row.Content
				}
			}
			if handle == "" || !strings.Contains(delivered, "["+handle+"]") || !strings.Contains(delivered, tc.quote) {
				t.Fatalf("provider omitted handle %q or quote %q: %s", handle, tc.quote, delivered)
			}
			if got := evidence.ResolveObservation(evidence.CitationRoots{}, ledger, handle, evidence.Triple{Excerpt: tc.quote}); got.Verdict != evidence.VerdictMatched {
				t.Fatalf("delivered quote resolved %+v, want matched", got)
			}
			for _, hidden := range []string{"status_code: 0", "program_id: program-test", "state: completed"} {
				if strings.Contains(delivered, hidden) {
					t.Fatalf("provider received the ledger prefix %q", hidden)
				}
				if got := evidence.ResolveObservation(evidence.CitationRoots{}, ledger, handle, evidence.Triple{Excerpt: hidden}); got.Verdict != evidence.VerdictUnverifiable {
					t.Errorf("hidden excerpt %q resolved %+v, want unverifiable", hidden, got)
				}
			}
			if got := evidence.ResolveObservation(evidence.CitationRoots{}, ledger, handle, evidence.Triple{}); got.Verdict != evidence.VerdictTraced {
				t.Fatalf("bare handle resolved %+v, want traced", got)
			}
		})
	}
}
