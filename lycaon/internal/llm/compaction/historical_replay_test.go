package compaction

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/internal/releasecontract/releasecontracttest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A stored call to a retired tool keeps its name, receipts and content through
// compaction and in what the provider is sent.
func TestStoredCallsToRetiredToolsSurviveCompactionAndProjection(t *testing.T) {
	catalog, err := os.ReadFile(filepath.Join(filepath.Dir(configlayout.FindModuleRoot()), "schemas", "agent-public-retirements.json"))
	testutil.FailErr(t, "read retirement record", err)
	retired, err := releasecontracttest.RetiredToolNames(catalog)
	testutil.FailErr(t, "decode retirement record", err)
	if len(retired) == 0 {
		t.Fatal("the retirement record names no tool")
	}
	status := 0
	for _, tool := range retired {
		t.Run(tool, func(t *testing.T) {
			body := `{"stored_by":"` + tool + `"}`
			msg := api.Message{
				ID:        "msg-" + tool,
				Role:      api.MessageRoleTool,
				Origin:    api.MessageOriginTool,
				Authority: api.ContentAuthorityNone,
				TrustTier: api.ContentTrustTierUntrusted,
				Content:   body,
				ToolResult: &api.ToolResult{
					Tool:       tool,
					ToolCallID: "call-" + tool,
					ToolArgs:   map[string]any{"path": "a.go"},
					Content:    body,
					Outcome:    api.ToolResultOutcomeCompleted,
					Invocation: &api.InvocationReceipt{ID: "inv-" + tool, Tool: tool, ToolCallID: "call-" + tool, Invoked: true},
					CommandProgram: &api.CommandProgramReceipt{
						ID: "prog-" + tool, ParentReceiptID: "inv-" + tool, State: "completed", StatusCode: &status,
					},
				},
			}
			kept := ContextMessageToAPI(ContextMessageFromAPI(msg)).ToolResult
			if kept == nil || kept.Invocation == nil || kept.CommandProgram == nil {
				t.Fatalf("compaction dropped the receipts: %+v", kept)
			}
			if kept.Invocation.Tool != tool || kept.CommandProgram.ID != "prog-"+tool {
				t.Fatalf("compaction changed the receipts: %+v", kept)
			}
			projected := transcript.Project([]api.Message{msg})
			if len(projected) == 0 || !strings.Contains(projected[len(projected)-1].Content, body) {
				t.Fatalf("the provider is not sent the stored content: %+v", projected)
			}
		})
	}
}
