package messageview

import (
	"encoding/xml"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/workercompletionxml"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerActionSurvives5KiBBriefCompaction(t *testing.T) {
	// Exceed InlineArgumentsBytes (4096) with a >5 KiB instruction payload.
	largeInstructions := "Audit imports across all packages\n" + strings.Repeat("context line for worker instructions\n", 160)
	args := map[string]any{
		"worker":       "auditor",
		"instructions": largeInstructions,
	}
	assistantMsg := api.Message{
		ID:     "asst-1",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "call-1",
			Name: "instruct_worker",
			Args: args,
		}},
	}
	toolMsg := api.Message{
		ID:     "tool-1",
		Role:   api.MessageRoleTool,
		Origin: api.MessageOriginTool,
		ToolResult: &api.ToolResult{
			Tool:               "instruct_worker",
			ToolCallID:         "call-1",
			AssistantMessageID: "asst-1",
			ToolArgs:           args,
			Content:            `{"worker":"auditor","outcome":"started"}`,
			Dispatch:           &api.WorkerDispatch{WorkerID: "job-5k", ChildSessionID: "child-5k", AgentType: "implementer"},
		},
	}

	projected := TranscriptMessagesWithOrigins([]api.Message{assistantMsg, toolMsg}, nil)
	call := projected[0].ToolCalls[0]
	if call.ArgsRef == nil || len(call.Args) != 0 {
		t.Fatalf("expected >5 KiB call args to compact: args=%+v ref=%+v", call.Args, call.ArgsRef)
	}
	if call.Action == nil || call.Action.Label != "Instruct worker" || call.Action.RowTarget != "auditor" || call.Action.Ran.Text != strings.TrimSpace(largeInstructions) || call.Action.Ran.Noun != "message" {
		t.Fatalf("call action lost target or ran across compaction: %+v", call.Action)
	}

	res := projected[1].ToolResult
	if res.ToolArgsRef == nil || len(res.ToolArgs) != 0 {
		t.Fatalf("expected >5 KiB result args to compact: args=%+v ref=%+v", res.ToolArgs, res.ToolArgsRef)
	}
	if res.Action == nil || res.Action.Label != "Instruct worker" || res.Action.RowTarget != "auditor" || res.Action.Ran.Text != strings.TrimSpace(largeInstructions) || res.Action.Ran.Noun != "message" {
		t.Fatalf("result action lost target or ran across compaction: %+v", res.Action)
	}
	if !reflect.DeepEqual(projected, TranscriptMessagesWithOrigins(projected, nil)) {
		t.Fatal("projection with compacted worker args is not idempotent")
	}
}

func TestTranscriptMessagesPassesOwningCallOriginNotToolOrigin(t *testing.T) {
	for _, tc := range []struct {
		name       string
		callOrigin api.MessageOrigin
		status     api.WorkerSummaryStatus
		wantNil    bool
		wantLabel  string
		wantTarget string
	}{
		{"model call omits task card before catalog label", api.MessageOriginModel, api.WorkerSummaryStatusComplete, true, "", ""},
		{"host pair finished", api.MessageOriginHost, api.WorkerSummaryStatusComplete, false, "Worker finished", "fixer"},
		{"host pair held", api.MessageOriginHost, api.WorkerSummaryStatusHeld, false, "Worker paused", "fixer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawEnv, _ := xml.MarshalIndent(workercompletionxml.Doc{
				Worker:    "fixer",
				AgentType: "implementer",
				State:     string(tc.status),
				Summary:   "Finished the round cleanly",
			}, "", "  ")
			env := strings.ReplaceAll(string(rawEnv), "&#xA;", "\n")
			asst := api.Message{
				ID:     "asst-1",
				Role:   api.MessageRoleAssistant,
				Origin: tc.callOrigin,
				ToolCalls: []api.ToolCall{{
					ID:   "call-1",
					Name: "task",
					Args: map[string]any{"job_id": "job-1", "agent_type": "implementer"},
				}},
			}
			tool := api.Message{
				ID:      "tool-1",
				Role:    api.MessageRoleTool,
				Origin:  api.MessageOriginTool,
				Content: env,
				ToolResult: &api.ToolResult{
					Tool:               "task",
					ToolCallID:         "call-1",
					AssistantMessageID: "asst-1",
					ToolArgs:           map[string]any{"job_id": "job-1", "agent_type": "implementer"},
					Content:            env,
					Dispatch:           &api.WorkerDispatch{WorkerID: "job-1", ChildSessionID: "child-1", AgentType: "implementer"},
				},
				WorkerSummary: &api.WorkerSummaryMeta{
					WorkerID:       "job-1",
					ChildSessionID: "child-1",
					WorkerName:     "fixer",
					AgentType:      "implementer",
					Status:         tc.status,
					Envelope:       env,
				},
			}
			projected := TranscriptMessagesWithOrigins([]api.Message{asst, tool}, nil)
			action := projected[1].ToolResult.Action
			if tc.wantNil {
				if action != nil {
					t.Fatalf("expected nil action for unlabeled model task call, got %+v", action)
				}
				return
			}
			if action == nil {
				t.Fatal("expected action descriptor")
			}
			if action.Label != tc.wantLabel || action.RowTarget != tc.wantTarget {
				t.Fatalf("got (%q, %q), want (%q, %q)", action.Label, action.RowTarget, tc.wantLabel, tc.wantTarget)
			}
			if action.Preview == nil || len(action.Preview.Lines) != 1 || action.Preview.Lines[0].Text != "Finished the round cleanly" {
				t.Fatalf("preview = %+v", action.Preview)
			}
		})
	}
}
