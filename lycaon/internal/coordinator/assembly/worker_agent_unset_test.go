package assembly

import (
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A worker session that names no agent gets no tool profile; it is refused
// rather than given another agent's tools.
func TestWorkerProfileRefusesUnsetAgent(t *testing.T) {
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{}))
	for _, agent := range []string{"", "  "} {
		sess := &api.Session{ID: "child", ParentSessionID: "parent", AgentType: agent}
		if _, err := testPromptSurface(engine).workerProfileID(t.Context(), sess); !errors.Is(err, errWorkerAgentUnset) {
			t.Fatalf("agent %q: err = %v, want errWorkerAgentUnset", agent, err)
		}
	}
}
