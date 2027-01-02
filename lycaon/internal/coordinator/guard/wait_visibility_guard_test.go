package guard

import (
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// parked is a call that waits for a worker.
func parked(id string) []api.ToolCall {
	return []api.ToolCall{{ID: id, Name: "command", Args: parkingArgs}}
}

var parkingArgs = map[string]any{"command": `wait "$db/records.db" "SELECT id FROM tasks WHERE kind = 'worker' AND state = 'done'"`}

func TestWaitVisibilityDerivesDebtFromDurableRows(t *testing.T) {
	user := api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Continue"}
	carrier := func(text string) api.Message {
		return api.Message{ID: text + "-id", Role: api.MessageRoleAssistant, Content: text, ToolCalls: parked("wait-1")}
	}
	note := api.Message{Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Visible status"}
	refused := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", Codes: []string{policycode.WaitHiddenText.String()}}}
	otherRefusal := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", Codes: []string{policycode.CommandOperandInvalid.String()}}}
	retracted := carrier("Retracted")
	retracted.DraftStatus = api.DraftStatusRejected
	finalReply := api.Message{Role: api.MessageRoleAssistant, Content: "Reply without tools"}
	for _, tc := range []struct {
		name      string
		history   []api.Message
		publishes bool
		worker    bool
		tool      string
		args      map[string]any
		blocked   bool
	}{
		{name: "AC-MID-04 unpublished text is owed", history: []api.Message{carrier("Status")}, publishes: true, tool: "command", blocked: true},
		{name: "sibling tool result keeps the debt", history: []api.Message{carrier("Status"), {Role: api.MessageRoleTool, Content: "ok"}}, publishes: true, tool: "command", blocked: true},
		{name: "AC-MID-13 silent step owes nothing", history: []api.Message{carrier(" \n")}, publishes: true, tool: "command"},
		{name: "AC-MID-13 parroted header owes nothing", history: []api.Message{carrier("⟦D:model:internal_step_note⟧\n⟦D⟧")}, publishes: true, tool: "command"},
		{name: "citation-only step says nothing", history: []api.Message{carrier("[read#3]")}, publishes: true, tool: "command"},
		{name: "AC-MID-08 current note settles the wait", history: []api.Message{carrier("Status"), note}, publishes: true, tool: "command"},
		{name: "a later note settles earlier deductions", history: []api.Message{carrier("One"), carrier("Two"), note}, publishes: true, tool: "command"},
		{name: "AC-MID-07 empty text does not clear old debt", history: []api.Message{carrier("Status"), carrier("")}, publishes: true, tool: "command", blocked: true},
		{name: "text after the latest note is owed", history: []api.Message{note, carrier("Status")}, publishes: true, tool: "command", blocked: true},
		{name: "a new intent starts clean", history: []api.Message{carrier("Status"), user}, publishes: true, tool: "command"},
		{name: "a retracted attempt is not speech", history: []api.Message{retracted}, publishes: true, tool: "command"},
		{name: "a tool-free reply is not a carrier", history: []api.Message{finalReply}, publishes: true, tool: "command"},
		{name: "AC-MID-19 private surface owes nothing", history: []api.Message{carrier("Status")}, tool: "command"},
		{name: "AC-MID-14 worker owes nothing", history: []api.Message{carrier("Status")}, publishes: true, worker: true, tool: "command"},
		{name: "ordinary call is not checked", history: []api.Message{carrier("Status")}, publishes: true, tool: "read"},
		{name: "a command that waits for its own job is not checked", history: []api.Message{carrier("Status")}, publishes: true, tool: "command", args: map[string]any{"command": "make & wait $!"}},
		{name: "no history", publishes: true, tool: "command"},
		{name: "AC-MID-09 exhausted repair stops refusing", history: []api.Message{carrier("Status"), refused}, publishes: true, tool: "command"},
		{name: "AC-MID-09 new text does not restart repair", history: []api.Message{carrier("Status"), refused, carrier("Changed")}, publishes: true, tool: "command"},
		{name: "an unrelated refusal spends nothing", history: []api.Message{carrier("Status"), otherRefusal, otherRefusal}, publishes: true, tool: "command", blocked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sess := &api.Session{ID: "coordinator"}
			if tc.worker {
				sess.ParentSessionID = "parent"
			}
			args := tc.args
			if args == nil {
				args = parkingArgs
			}
			gc := oar.NewGuardContext()
			if !sess.IsWorkerChild() && tc.publishes && ParksOnHostCondition(t.Context(), tc.tool, args) && DeriveWaitVisibility(t.Context(), tc.history).Pending() {
				ObserveReachedWait(t.Context(), tc.history, gc)
			}
			if got := hasRejectCode(t, gc, policycode.WaitHiddenText.String()); got != tc.blocked {
				t.Fatalf("blocked=%v, want %v: %+v", got, tc.blocked, gc.Session)
			}
		})
	}
}

func TestWaitVisibilityResetsRepairAfterAnyNote(t *testing.T) {
	carrier := api.Message{Role: api.MessageRoleAssistant, Content: "Status", ToolCalls: parked("w")}
	refused := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", Codes: []string{policycode.WaitHiddenText.String()}}}
	note := api.Message{Role: api.MessageRoleAssistant, Kind: api.MessageKindAgentNote, Content: "Visible"}
	got := DeriveWaitVisibility(t.Context(), []api.Message{carrier, refused, carrier, refused, note, carrier})
	if !got.Pending() || got.RefusedWaits != 0 {
		t.Fatalf("visibility = %+v", got)
	}
}

func TestFallbackSettlesPerDebt(t *testing.T) {
	carrier := func(text string) api.Message {
		return api.Message{Role: api.MessageRoleAssistant, Content: text, ToolCalls: parked("w")}
	}
	refused := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", Codes: []string{policycode.WaitHiddenText.String()}}}
	ran := api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "w"}}
	for _, tc := range []struct {
		name    string
		history []api.Message
		want    bool
	}{
		{"exhausted, not yet settled", []api.Message{carrier("Status"), refused, carrier("")}, true},
		{"a wait went ahead", []api.Message{carrier("Status"), refused, carrier(""), ran, carrier("")}, false},
		{"newer text is new debt", []api.Message{carrier("Status"), refused, carrier(""), ran, carrier("Changed")}, true},
		{"a command that does not wait settles nothing", []api.Message{carrier("Status"), refused, {Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "r", Name: "command", Args: map[string]any{"command": "ls"}}}}, {Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "r"}}}, true},
		{"a wait before refusal settles nothing", []api.Message{carrier("Status"), ran, refused, carrier("")}, true},
		{"no debt", []api.Message{carrier("")}, false},
	} {
		if got := DeriveWaitVisibility(t.Context(), tc.history).NeedsFallback(); got != tc.want {
			t.Errorf("%s: needs fallback = %v", tc.name, got)
		}
	}
}
