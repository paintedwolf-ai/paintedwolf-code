package promptloop

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSettledProgressBasis(t *testing.T) {
	const userID = "opening"
	fixture := func() []api.Message {
		receipt := &api.InvocationReceipt{
			ID: "receipt", Tool: "update_progress", ToolCallID: "call", Owner: "progress",
			Status: api.InvocationStatusCompleted, Invoked: true, Evidence: api.InvocationEvidence{Kind: "commit", Ref: "committed"},
		}
		return []api.Message{
			{ID: userID, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, Content: "Write amber to note.txt. Read note.txt and report its contents."},
			{ID: "committed", Role: api.MessageRoleTool, Origin: api.MessageOriginTool, ToolResult: &api.ToolResult{Tool: "update_progress", ToolCallID: "call", Invocation: receipt}},
		}
	}
	for _, name := range []string{"unique among five", "newer user", "wrong opening", "later tool", "host impersonation", "failed invocation", "unlinked commit", "cross-session", "ambiguous pending", "earlier prerequisite", "old pending", "already done", "different action", "unrelated resource", "check absent", "foreign instruction"} {
		t.Run(name, func(t *testing.T) {
			history := fixture()
			opening := userID
			scope := "session"
			added := []string{"p1", "p2", "p3", "p4", "p5"}
			rows := []progress.Row{
				{ID: "p1", Label: "Write amber to note.txt", State: "pending"},
				{ID: "p2", Label: "Read note.txt", State: "pending"},
				{ID: "p3", Label: "Report contents", State: "pending"},
				{ID: "p4", Label: "Inspect results", State: "pending"},
				{ID: "p5", Label: "Run checks", State: "optional"},
			}
			ref := history[1].ToolResult
			switch name {
			case "newer user":
				history = append(history, api.Message{ID: "newer", Role: api.MessageRoleUser, Content: "A different task"})
			case "wrong opening":
				opening = "another"
			case "later tool":
				history = append(history, api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command"}})
			case "host impersonation":
				history[1].Origin = api.MessageOriginHost
			case "failed invocation":
				ref.Invocation.Status = api.InvocationStatusError
			case "unlinked commit":
				ref.Invocation.Evidence.Ref = "unrelated"
			case "cross-session":
				scope = "other"
			case "ambiguous pending":
				rows[3].Label = "Write a backup of note.txt"
			case "earlier prerequisite":
				rows[0], rows[1] = rows[1], rows[0]
			case "old pending":
				added = added[1:]
			case "already done":
				rows[0].State = "done"
			case "different action":
				rows[0].Label = "Delete note.txt"
			case "unrelated resource":
				rows[0].Label = "Write to unrelated.txt"
			case "check absent":
				history[0].Content = "Write amber to note.txt."
			case "foreign instruction":
				history[0].Origin = api.MessageOriginAttachment
				history[0].Authority = api.ContentAuthorityNone
			}
			content, err := json.Marshal(map[string]any{"added_item_ids": added, "snapshot": progress.RequestSnapshot{ScopeSessionID: scope, Rows: rows}})
			testutil.FailErr(t, "encode committed progress", err)
			ref.Content = string(content)
			msg, receipt, _ := settledProgressBasis(history, "session", opening)
			if name != "unique among five" {
				if msg != nil || receipt != "" {
					t.Fatalf("used ineligible basis: %+v %s", msg, receipt)
				}
				return
			}
			if msg == nil || msg.Authority != api.ContentAuthorityNone || msg.Origin != api.MessageOriginHost || receipt != "receipt" {
				t.Fatalf("basis = %+v, %q", msg, receipt)
			}
			var basis map[string]string
			if err := json.Unmarshal([]byte(msg.Content), &basis); err != nil || basis["settled_progress_row"] != "p1" || basis["user_requested_check"] != "Read note.txt and report its contents." {
				t.Fatalf("basis content: %v, %v", basis, err)
			}
		})
	}
}
