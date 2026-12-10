package rules

import (
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// Dispatch class follows the capabilities an agent declares, so every agent with
// a discovery or critique capability is classified without being listed here.
func TestAgentTaskClassFollowsDeclaredCapabilities(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"repo-researcher", "path-explorer", "security-reviewer", "web-researcher"} {
		if !isResearchAgentTask(map[string]any{"agent_type": agent}) {
			t.Errorf("%s declares a discovery capability but is not a research task", agent)
		}
	}
	for _, agent := range []string{"plan-reviewer", "plan-reviewer-alt", "code-reviewer", "skeptic"} {
		if !isCriticAgentTask(map[string]any{"agent_type": agent}) {
			t.Errorf("%s declares a critique capability but is not a critic task", agent)
		}
	}
	for _, class := range []struct {
		name string
		fn   func(map[string]any) bool
	}{{"research", isResearchAgentTask}, {"critic", isCriticAgentTask}} {
		if class.fn(map[string]any{"agent_type": "implementer"}) {
			t.Errorf("implementer classified as %s", class.name)
		}
		if class.fn(map[string]any{"agent_type": "not-an-agent"}) {
			t.Errorf("unregistered agent classified as %s", class.name)
		}
	}
}

// A file-changing worker task follows the named agent's tool profile, the same
// fact high_risk_tool reads, for every agent and every worker-round tool.
func TestFileChangingWorkerTaskFollowsProfiles(t *testing.T) {
	t.Parallel()
	agents, err := agentdef.LoadEffective()
	if err != nil {
		t.Fatalf("load agents: %v", err)
	}
	for _, tool := range toolcontract.ClassMembers(toolcontract.ClassStartsWorkerRound) {
		for _, agent := range agents {
			args := map[string]any{"agent_type": agent.ID}
			if got, want := fileChangingWorkerTask(tool, args), conditions.NamedAgentChangesFiles(tool, args); got != want {
				t.Errorf("%s(%s) = %v, want %v", tool, agent.ID, got, want)
			}
		}
	}
}
