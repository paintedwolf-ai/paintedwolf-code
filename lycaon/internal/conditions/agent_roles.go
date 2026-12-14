package conditions

import (
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
)

// agentWritesPlans reports whether agent declares the plan capability. An
// agent the catalog does not know, or one declaring no capability, does not.
func agentWritesPlans(agent string) bool {
	return agentdef.DeclaresAny(strings.TrimSpace(agent), agentdef.CapabilityPlan)
}
