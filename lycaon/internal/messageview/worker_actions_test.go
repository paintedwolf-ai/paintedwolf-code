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

	projected := TranscriptMessagesWithContext([]api.Message{assistantMsg, toolMsg}, nil, nil)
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
	if !reflect.DeepEqual(projected, TranscriptMessagesWithContext(projected, nil, nil)) {
		t.Fatal("projection with compacted worker args is not idempotent")
	}
}

func TestTranscriptMessagesPassesOwningCallOriginNotToolOrigin(t *testing.T) {
	for _, tc := range []struct {
		name       string
		callOrigin api.MessageOrigin
		status     api.WorkerSummaryStatus
		wantLabel  string
		wantTarget string
	}{
		{"model call uses the catalog label", api.MessageOriginModel, api.WorkerSummaryStatusComplete, "Start worker", "fixer"},
		{"host pair finished", api.MessageOriginHost, api.WorkerSummaryStatusComplete, "Worker finished", "fixer"},
		{"host pair held", api.MessageOriginHost, api.WorkerSummaryStatusHeld, "Worker paused", "fixer"},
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
			projected := TranscriptMessagesWithContext([]api.Message{asst, tool}, nil, nil)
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

func TestTranscriptProjectionEnrichesImmutableDispatchCardFromAppendOnlyCompletion(t *testing.T) {
	rawEnv, _ := xml.MarshalIndent(workercompletionxml.Doc{
		Worker:    "fixer",
		AgentType: "implementer",
		State:     string(api.WorkerSummaryStatusComplete),
		Summary:   "Finished the round cleanly",
	}, "", "  ")
	env := strings.ReplaceAll(string(rawEnv), "&#xA;", "\n")
	asst := api.Message{
		ID:     "asst-1",
		Role:   api.MessageRoleAssistant,
		Origin: api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{
			ID:   "call-1",
			Name: "task",
			Args: map[string]any{"job_id": "job-1", "agent_type": "implementer"},
		}},
	}
	dispatchTool := api.Message{
		ID:      "tool-1",
		Role:    api.MessageRoleTool,
		Origin:  api.MessageOriginTool,
		Content: `{"job_id":"job-1","status":"enqueued","agent_type":"implementer"}`,
		ToolResult: &api.ToolResult{
			Tool:               "task",
			ToolCallID:         "call-1",
			AssistantMessageID: "asst-1",
			ToolArgs:           map[string]any{"job_id": "job-1", "agent_type": "implementer"},
			Content:            `{"job_id":"job-1","status":"enqueued","agent_type":"implementer"}`,
			Dispatch:           &api.WorkerDispatch{WorkerID: "job-1", ChildSessionID: "child-1", AgentType: "implementer"},
		},
	}
	completion := api.Message{
		ID:         "comp-1",
		Role:       api.MessageRoleUser,
		Origin:     api.MessageOriginHost,
		Authority:  api.ContentAuthorityNone,
		TrustTier:  api.ContentTrustTierTrusted,
		Visibility: api.MessageVisibilityInternal,
		Content:    env,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID:       "job-1",
			ChildSessionID: "child-1",
			WorkerName:     "fixer",
			AgentType:      "implementer",
			Status:         api.WorkerSummaryStatusComplete,
			Envelope:       env,
		},
	}
	projected := TranscriptMessagesWithContext([]api.Message{asst, dispatchTool, completion}, nil, nil)
	if len(projected) != 3 {
		t.Fatalf("len(projected) = %d, want 3", len(projected))
	}
	// Dispatch row card receives the completed WorkerSummary and preview, while stored dispatchTool stays unmutated.
	if dispatchTool.WorkerSummary != nil {
		t.Fatal("input dispatchTool was mutated")
	}
	if projected[1].WorkerSummary == nil || projected[1].WorkerSummary.WorkerID != "job-1" {
		t.Fatalf("projected dispatch row missing WorkerSummary: %+v", projected[1].WorkerSummary)
	}
	action := projected[1].ToolResult.Action
	if action == nil || action.Label != "Start worker" || action.RowTarget != "fixer" ||
		action.Preview == nil || len(action.Preview.Lines) != 1 || action.Preview.Lines[0].Text != "Finished the round cleanly" {
		t.Fatalf("projected dispatch card = %+v", action)
	}
	// Completion row remains internal with no second tool card.
	if projected[2].ToolResult != nil || projected[2].Visibility != api.MessageVisibilityInternal {
		t.Fatalf("completion row must remain internal without a second tool card: %+v", projected[2])
	}
}

func TestTranscriptProjectionClearsStaleSourceContextOnNewerSummary(t *testing.T) {
	heldRaw, _ := xml.MarshalIndent(workercompletionxml.Doc{
		Worker:    "fixer",
		AgentType: "implementer",
		State:     string(api.WorkerSummaryStatusHeld),
		Summary:   "Paused mid-round",
	}, "", "  ")
	doneRaw, _ := xml.MarshalIndent(workercompletionxml.Doc{
		Worker:    "fixer",
		AgentType: "implementer",
		State:     string(api.WorkerSummaryStatusComplete),
		Summary:   "Completed cleanly",
	}, "", "  ")
	asst := api.Message{
		ID:        "asst-1",
		Role:      api.MessageRoleAssistant,
		Origin:    api.MessageOriginModel,
		ToolCalls: []api.ToolCall{{ID: "call-1", Name: "task"}},
	}
	dispatchTool := api.Message{
		ID:      "tool-1",
		Role:    api.MessageRoleTool,
		Origin:  api.MessageOriginTool,
		Content: `{"job_id":"job-1","status":"enqueued"}`,
		ToolResult: &api.ToolResult{
			Tool:               "task",
			ToolCallID:         "call-1",
			AssistantMessageID: "asst-1",
			Dispatch:           &api.WorkerDispatch{WorkerID: "job-1", ChildSessionID: "child-1", AgentType: "implementer"},
		},
	}
	staleCtx := &api.SourceContext{Locations: []api.NavigationTarget{{RootID: "root-stale", Path: "stale.go", EntryKind: api.NavigationEntryKindFile}}}
	heldSummary := api.Message{
		ID:            "comp-held",
		Role:          api.MessageRoleUser,
		Origin:        api.MessageOriginHost,
		Visibility:    api.MessageVisibilityInternal,
		SourceContext: staleCtx,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID:       "job-1",
			ChildSessionID: "child-1",
			WorkerName:     "fixer",
			AgentType:      "implementer",
			Status:         api.WorkerSummaryStatusHeld,
			Envelope:       string(heldRaw),
			SourceContext:  staleCtx,
		},
	}
	completeSummary := api.Message{
		ID:         "comp-done",
		Role:       api.MessageRoleUser,
		Origin:     api.MessageOriginHost,
		Visibility: api.MessageVisibilityInternal,
		WorkerSummary: &api.WorkerSummaryMeta{
			WorkerID:       "job-1",
			ChildSessionID: "child-1",
			WorkerName:     "fixer",
			AgentType:      "implementer",
			Status:         api.WorkerSummaryStatusComplete,
			Envelope:       string(doneRaw),
		},
	}
	projected := TranscriptMessagesWithContext([]api.Message{asst, dispatchTool, heldSummary, completeSummary}, nil, nil)
	if projected[1].WorkerSummary == nil || projected[1].WorkerSummary.Status != api.WorkerSummaryStatusComplete {
		t.Fatalf("expected newer complete summary, got %+v", projected[1].WorkerSummary)
	}
	if projected[1].SourceContext != nil {
		t.Fatalf("stale SourceContext leaked from earlier summary: %+v", projected[1].SourceContext)
	}
}
