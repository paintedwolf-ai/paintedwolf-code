package messageview

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

func withTaskCatalogLabel(t *testing.T) {
	t.Helper()
	restore := actioncard.SetCatalogLabelForTest(func(tool string) string {
		if tool == "task" {
			return "Start worker"
		}
		return toolpresentation.Label(tool)
	})
	t.Cleanup(restore)
}

func TestWorkerActionSurvives5KiBBriefCompaction(t *testing.T) {
	withTaskCatalogLabel(t)

	// Exceed InlineArgumentsBytes (4096) with a 5 KiB brief payload.
	largeDetails := strings.Repeat("context line for worker brief\n", 200)
	args := map[string]any{
		"name":       "auditor",
		"agent_type": "implementer",
		"brief": map[string]any{
			"goal":      "Audit imports across all packages",
			"done_when": []string{largeDetails},
		},
	}
	assistantMsg := api.Message{
		ID:     "asst-1",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "call-1",
			Name: "task",
			Args: args,
		}},
	}
	toolMsg := api.Message{
		ID:     "tool-1",
		Role:   api.MessageRoleTool,
		Origin: api.MessageOriginTool,
		ToolResult: &api.ToolResult{
			Tool:               "task",
			ToolCallID:         "call-1",
			AssistantMessageID: "asst-1",
			ToolArgs:           args,
			Content:            `{"job_id":"job-5k","status":"enqueued"}`,
			Dispatch:           &api.WorkerDispatch{WorkerID: "job-5k", ChildSessionID: "child-5k", AgentType: "implementer"},
		},
	}

	projected := TranscriptMessages([]api.Message{assistantMsg, toolMsg})
	call := projected[0].ToolCalls[0]
	if call.ArgsRef == nil || len(call.Args) != 0 {
		t.Fatalf("expected 5 KiB call args to compact: args=%+v ref=%+v", call.Args, call.ArgsRef)
	}
	if call.Action == nil || call.Action.Label != "Start worker" || call.Action.RowTarget != "auditor" || call.Action.Ran.Text != "Audit imports across all packages" || call.Action.Ran.Noun != "brief" {
		t.Fatalf("call action lost target or ran across compaction: %+v", call.Action)
	}

	res := projected[1].ToolResult
	if res.ToolArgsRef == nil || len(res.ToolArgs) != 0 {
		t.Fatalf("expected 5 KiB result args to compact: args=%+v ref=%+v", res.ToolArgs, res.ToolArgsRef)
	}
	if res.Action == nil || res.Action.Label != "Start worker" || res.Action.RowTarget != "auditor" || res.Action.Ran.Text != "Audit imports across all packages" || res.Action.Ran.Noun != "brief" {
		t.Fatalf("result action lost target or ran across compaction: %+v", res.Action)
	}
	if !reflect.DeepEqual(projected, TranscriptMessages(projected)) {
		t.Fatal("projection with compacted worker args is not idempotent")
	}
}

func TestTranscriptMessagesPassesOwningCallOriginNotToolOrigin(t *testing.T) {
	withTaskCatalogLabel(t)

	for _, tc := range []struct {
		name       string
		callOrigin api.MessageOrigin
		status     api.WorkerSummaryStatus
		wantLabel  string
		wantTarget string
	}{
		{"model call finished", api.MessageOriginModel, api.WorkerSummaryStatusComplete, "Start worker", "fixer"},
		{"host pair finished", api.MessageOriginHost, api.WorkerSummaryStatusComplete, "Worker finished", "fixer"},
		{"host pair held", api.MessageOriginHost, api.WorkerSummaryStatusHeld, "Worker paused", "fixer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := workercompletion.FormatWorkerCompletionEnvelope(workercompletion.WorkerCompletionEnvelope{
				Worker:         "fixer",
				JobID:          "job-1",
				ChildSessionID: "child-1",
				AgentType:      "implementer",
				State:          string(tc.status),
				Summary:        "Finished the round cleanly",
			})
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
			projected := TranscriptMessages([]api.Message{asst, tool})
			action := projected[1].ToolResult.Action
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
