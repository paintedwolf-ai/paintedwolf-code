package promptloop

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

// An overlay promote result keeps its structure when its spill code was raised
// or its payload carries conflicts, never because its text names the code.
func TestOverlayPromoteDietStampFollowsRaisedCode(t *testing.T) {
	conflict := `{"job_id":"j","conflict_digest":[{"path":"a.go"}]}`
	for _, tool := range []string{"preview_overlay", "promote_overlay", "read"} {
		for _, content := range []string{"spilled preview mentioning " + compaction.OverlayPromoteSpillCode, conflict} {
			for _, codes := range [][]string{nil, {compaction.OverlayPromoteSpillCode}} {
				msg := &api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Content: content, Codes: codes}}
				stampDietFieldsOnCommit(tool, msg)
				want := tooloutput.IsOverlayPromoteTool(tool) && (content == conflict || slices.Contains(codes, compaction.OverlayPromoteSpillCode))
				if got := msg.DietStampSource == compaction.DietStampSourceOverlayMerge; got != want {
					t.Errorf("%s, codes %v, content %q: stamped %v, want %v", tool, codes, content, got, want)
				}
			}
		}
	}
	stampDietFieldsOnCommit("preview_overlay", nil)
}
