package actioncard

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCallsOnOnePageShareAFoldAndNameTheirStep(t *testing.T) {
	tools := toolcontract.FamilyMembers(toolcontract.FamilyPage)
	if len(tools) == 0 {
		t.Fatal("no page controls selected")
	}
	for _, tool := range tools {
		step := toolpresentation.SessionStep(tool)
		if step == "" {
			t.Fatalf("missing declared session step for %q", tool)
		}
		d := ForResult(ResultInput{Result: api.ToolResult{Tool: tool, ToolArgs: map[string]any{"id": " page-1 "}}})
		if d == nil || d.FoldKey != "page:page-1" {
			t.Fatalf("%s: page descriptor %+v", tool, d)
		}
		if steps, _ := fact(d.Facts, api.ActionFactSteps); len(steps.Sequence) != 1 || steps.Sequence[0] != step {
			t.Fatalf("%s: steps %+v", tool, steps)
		}
	}
	if d := ForResult(ResultInput{Result: api.ToolResult{Tool: "page_act"}}); d.FoldKey != "" {
		t.Fatalf("a call naming no page folded: %q", d.FoldKey)
	}
}
