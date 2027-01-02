package workeradmission

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestAStartWithoutAnAgentTypeNamesTheOnesOnOffer(t *testing.T) {
	roster := []string{"implementer", "repo-researcher"}
	ctx := toolpolicy.WithAgentRoster(t.Context(), &inject.AgentRoster{Declared: append([]string{"plan-writer"}, roster...), Effective: roster})
	_, err := TaskIdentityResolver{}.Resolve(ctx, "chat", map[string]any{"brief": map[string]any{"goal": "work", "done_when": []any{"done"}}})
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code != policycode.ToolArgsInvalid {
		t.Fatalf("refusal = %v", err)
	}
	if agents, _ := reject.Data["workflow_allowed_agents"].([]string); !slices.Equal(agents, roster) {
		t.Fatalf("agents = %v, want %v", reject.Data["workflow_allowed_agents"], roster)
	}
}
