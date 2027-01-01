package api_test

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// Some stored chats hold the card of an ended worker as a second result of the
// command that started it. The model's history keeps the command's own result,
// whichever of the two was stored first, and every result of a call that started
// a worker itself.
func TestPromptHistoryKeepsTheOwnResultOfACallThatStartedAWorker(t *testing.T) {
	call := func(id, tool string) api.Message {
		return api.Message{ID: "call-" + id, Role: api.MessageRoleAssistant, Origin: api.MessageOriginModel, ToolCalls: []api.ToolCall{{ID: id, Name: tool}}}
	}
	own := func(id, tool string) api.Message {
		return api.Message{ID: "own-" + id, Role: api.MessageRoleTool, Content: "done", ToolResult: &api.ToolResult{Tool: tool, ToolCallID: id, AssistantMessageID: "call-" + id, Content: "done"}}
	}
	card := func(id, job string) api.Message {
		msg := own(id, "task")
		msg.ID = "card-" + job
		msg.ToolResult.Dispatch = &api.WorkerDispatch{WorkerID: job}
		return msg
	}
	for name, stored := range map[string][]api.Message{
		"card last":    {call("c", "command"), own("c", "command"), card("c", "one"), card("c", "two")},
		"card first":   {call("c", "command"), card("c", "one"), own("c", "command")},
		"card between": {call("c", "command"), card("c", "one"), own("c", "command"), card("c", "two")},
	} {
		got := api.FilterPromptHistory(stored)
		if len(got) != 2 || got[0].ID != "call-c" || got[1].ID != "own-c" {
			t.Errorf("%s: the history is %+v", name, got)
		}
	}
	released := []api.Message{call("t", "task"), card("t", "one")}
	if got := api.FilterPromptHistory(released); len(got) != 2 || got[1].ID != "card-one" {
		t.Errorf("a released tool's own result left the history: %+v", got)
	}
}
