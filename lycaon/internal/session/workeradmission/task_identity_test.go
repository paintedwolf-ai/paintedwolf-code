package workeradmission

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestTaskWithoutAnAgentNamesTheOnesOnOffer(t *testing.T) {
	roster := []string{"implementer", "repo-researcher"}
	meta := guard.ApplySpawnAllowlistSchema(tools.ToolMeta{Name: toolcontract.ToolTask}, roster)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{toolcontract.ToolTask}).
		WithSchemas(map[string]map[string]any{toolcontract.ToolTask: meta.ArgsSchema}))
	_, err := TaskIdentityResolver{}.Resolve(ctx, "chat", map[string]any{"brief": map[string]any{"goal": "work", "done_when": []any{"done"}}})
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("refusal = %v", err)
	}
	if agents, _ := reject.Data["workflow_allowed_agents"].([]string); !slices.Equal(agents, roster) {
		t.Fatalf("agents = %v, want %v", reject.Data["workflow_allowed_agents"], roster)
	}
}
