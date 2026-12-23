package assembly

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// The index is read once per turn: a build that publishes mid-turn changes
// neither the standing index nor overlay placement until the next turn, and
// only live turns ask the owner to warm it.
func TestAgentsMDIndexIsPinnedPerTurn(t *testing.T) {
	published := AgentsMDIndex{}
	var reads, warms int
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{AgentsMD: AgentsMD{Index: func(_ context.Context, _ *api.Session, warm bool) AgentsMDIndex {
		reads++
		if warm {
			warms++
		}
		return published
	}}}))
	sess := &api.Session{ID: "session"}
	overlay := testPolicyMsg("r1", ".paintedwolf/AGENTS.md", "overlay")
	delivery := AgentsMDPolicyDelivery{Messages: []api.Message{overlay}, ActiveRootID: "r1"}

	turn := &TurnAssemblyScratch{}
	assembler := testTurnContext(engine)
	for request := range 3 {
		if request == 1 {
			published = AgentsMDIndex{Message: api.Message{Role: api.MessageRoleSystem, Content: "session index"}, RootOnly: true}
		}
		if messages := assembler.agentsMDIndexInject(t.Context(), sess, turn); len(messages) != 0 {
			t.Fatalf("request %d: index published mid-turn entered the standing prefix: %+v", request, messages)
		}
		if pre, _ := splitPreHistoryAgentsMDPolicies(delivery, assembler.agentsMDIndex(t.Context(), sess, turn)); len(pre) != 0 {
			t.Fatalf("request %d: overlay promoted before the turn's index showed no nested policy", request)
		}
	}
	if reads != 1 || warms != 1 {
		t.Fatalf("index reads=%d warms=%d within one live turn, want 1 and 1", reads, warms)
	}

	next := &TurnAssemblyScratch{}
	messages := assembler.agentsMDIndexInject(t.Context(), sess, next)
	if len(messages) != 1 || messages[0].Content != "session index" || !messages[0].ContextPinned {
		t.Fatalf("next turn index = %+v, want the published index pinned in context", messages)
	}
	if pre, _ := splitPreHistoryAgentsMDPolicies(delivery, assembler.agentsMDIndex(t.Context(), sess, next)); len(pre) != 1 {
		t.Fatal("root-only index did not promote the overlay on the next turn")
	}

	projection := &TurnAssemblyScratch{projection: true}
	assembler.agentsMDIndex(t.Context(), sess, projection)
	if warms != 2 || reads != 3 {
		t.Fatalf("projection warmed the index: reads=%d warms=%d", reads, warms)
	}
}
