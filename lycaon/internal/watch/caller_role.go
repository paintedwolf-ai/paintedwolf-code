package watch

import (
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
)

// workerProfile reports a calling tool profile that no coordinator-role agent
// runs on. An unattributed call has no profile and is not a worker's.
func workerProfile(profileID string) bool {
	profileID = strings.TrimSpace(profileID)
	return profileID != "" && !agentdef.ToolProfileServesRole(profileID, agentdef.TopologyRoleCoordinator)
}
