package compaction

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A2: Replay both released native evidence/anchor receipts and command-backed
// receipts for retired summarize and survey_repo tools through compaction,
// provider projection, and Den action cards while rejecting swapped identities.
func TestRetiredOrientationReceiptsReplayThroughCompactionProjectionAndCards(t *testing.T) {
	status := 0

	// 1. Released native evidence/anchor family (summarize with anchors[]).
	nativeSummarizeBody, err := json.Marshal(map[string]any{
		"task": "explain auth",
		"anchors": []map[string]any{{
			"handle":  "summarize#1",
			"path":    "internal/auth/gate.go",
			"line":    14,
			"excerpt": "func Authorize(req Request) error",
		}},
	})
	testutil.FailErr(t, "marshal native summarize", err)
	nativeContent := "[summarize#2]\n" + string(nativeSummarizeBody)

	if handles := evidence.ExtractEmbeddedHandles(nativeContent, "summarize#2"); len(handles) != 1 || handles[0] != "summarize#1" {
		t.Fatalf("ExtractEmbeddedHandles = %v, want [summarize#1]", handles)
	}
	if kind := evidence.ActiveBinding().ToolKind("summarize"); kind != "summarize" {
		t.Fatalf("ToolKind(summarize) = %q, want summarize", kind)
	}
	if kind := evidence.ActiveBinding().ToolKind("survey_repo"); kind != "survey" {
		t.Fatalf("ToolKind(survey_repo) = %q, want survey", kind)
	}

	// 2. Command-backed family for both retired tools.
	for _, tc := range []struct {
		tool        string
		args        map[string]any
		wantSubject string
		body        string
	}{
		{
			tool:        "summarize",
			args:        map[string]any{"path": "internal/auth/gate.go", "task": "explain auth"},
			wantSubject: "summarize --path internal/auth/gate.go --focus 'explain auth'",
			body:        nativeContent,
		},
		{
			tool:        "survey_repo",
			args:        map[string]any{"path": "internal/auth", "bundle": "layout_overview"},
			wantSubject: "repo-map --path internal/auth --bundle layout_overview",
			body:        `{"bundle":"layout_overview","digest":"internal/auth layout"}`,
		},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			msg := api.Message{
				ID:              "msg-" + tc.tool,
				Role:            api.MessageRoleTool,
				Origin:          api.MessageOriginTool,
				Authority:       api.ContentAuthorityNone,
				TrustTier:       api.ContentTrustTierUntrusted,
				Content:         tc.body,
				EvidenceHandles: []string{"summarize#2"},
				ToolResult: &api.ToolResult{
					Tool:       tc.tool,
					ToolCallID: "call-" + tc.tool,
					ToolArgs:   tc.args,
					Content:    tc.body,
					Outcome:    api.ToolResultOutcomeCompleted,
					Invocation: &api.InvocationReceipt{
						ID:         "inv-" + tc.tool,
						Tool:       tc.tool,
						ToolCallID: "call-" + tc.tool,
						Invoked:    true,
					},
					CommandProgram: &api.CommandProgramReceipt{
						ID:              "prog-" + tc.tool,
						ParentReceiptID: "inv-" + tc.tool,
						State:           "completed",
						StatusCode:      &status,
						Activities: []api.CommandActivity{{
							ID:           "act-1",
							State:        "completed",
							StatusCode:   &status,
							ExecutionIDs: []string{"exec-1"},
						}},
					},
				},
			}

			// Compaction round-trip preserves Invocation and CommandProgram receipts.
			ctxMsg := ContextMessageFromAPI(msg)
			if ctxMsg.CommandResult == nil {
				t.Fatalf("ContextMessageFromAPI(%s) dropped CommandResult provenance", tc.tool)
			}
			roundTripped := ContextMessageToAPI(ctxMsg)
			if roundTripped.ToolResult == nil || roundTripped.ToolResult.Invocation == nil || roundTripped.ToolResult.CommandProgram == nil {
				t.Fatalf("ContextMessageToAPI(%s) lost command receipts: %+v", tc.tool, roundTripped.ToolResult)
			}
			if roundTripped.ToolResult.Invocation.Tool != tc.tool || roundTripped.ToolResult.CommandProgram.ID != "prog-"+tc.tool {
				t.Fatalf("ContextMessageToAPI(%s) corrupted receipt binding: %+v", tc.tool, roundTripped.ToolResult)
			}

			// Provider projection preserves content without corrupting history.
			projected := transcript.Project([]api.Message{msg})
			if len(projected) == 0 || !strings.Contains(projected[len(projected)-1].Content, tc.body) {
				t.Fatalf("transcript.Project(%s) = %+v", tc.tool, projected)
			}

			// Den action card preserves display subject and receipt/output links.
			card := actioncard.ForActivity(*msg.ToolResult.CommandProgram, msg.ToolResult.CommandProgram.Activities[0], *msg.ToolResult, nil)
			if card.Ran.Text != tc.wantSubject {
				t.Fatalf("actioncard Ran.Text = %q, want %q", card.Ran.Text, tc.wantSubject)
			}
			if len(card.Links) < 2 {
				t.Fatalf("actioncard Links = %+v, want input/output/receipt links", card.Links)
			}
		})
	}
}
