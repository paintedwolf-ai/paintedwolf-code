package workflow

import (
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
)

// coordinatorAgent reports an agent that declares the coordinator topology
// role; such an agent is never a fanout leg.
func coordinatorAgent(agentType string) bool {
	return agentdef.IsCoordinator(strings.TrimSpace(agentType))
}
