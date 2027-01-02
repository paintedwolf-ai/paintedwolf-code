package evidence_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance/ledgertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPopulateSummarizePackRecord_indexesIdentityPaths(t *testing.T) {
	content := `{"task":"t","pack":{"identity":[{"path":"packages/core/package.json","kind":"file"},{"path":"packages","kind":"dir_map"}]}}`
	rec := evidence.BuildEvidenceRecord(evidence.CitationRoots{}, "summarize", map[string]any{"path": "packages"}, evidence.ToolOutput{Body: content})
	paths := evidence.IndexedPathsForRecord(rec)
	if len(paths) < 2 {
		t.Fatalf("paths = %v", paths)
	}
}

func TestBuildLedgerFromTranscript_summarizePackOnly(t *testing.T) {
	content := `{"task":"Overview of packages/app","completeness":"complete","pack":{"identity":[{"path":"packages/app","kind":"dir_map"},{"path":"packages/app/package.json","kind":"file","line_count":42}]}}`
	msgs := []api.Message{
		{
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{Name: "summarize", ID: "c1", Args: map[string]any{"path": "packages/app"}}},
		},
		{Role: api.MessageRoleTool, Content: content, ToolResult: &api.ToolResult{Content: content, Outcome: api.ToolResultOutcomeCompleted}},
	}
	ev := ledgertest.BuildFromMessages(t.TempDir(), msgs)
	if !slices.Contains(evidence.ObservedPathsSorted(ev), "packages/app/package.json") {
		t.Fatalf("expected packages/app/package.json observed, got %v", evidence.ObservedPathsSorted(ev))
	}
	rec, ok := evidence.ResolveHandle(ev, "summarize#1")
	if !ok {
		t.Fatal("expected summarize#1 parent handle")
	}
	if len(rec.Body) == 0 || rec.Body[0] != "Overview of packages/app" {
		t.Fatalf("parent body = %v", rec.Body)
	}
}
