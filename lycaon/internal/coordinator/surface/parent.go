package surface

import (
	"strings"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/pkg/api"
)

// IsCoordinatorSession reports a session whose agent declares the coordinator
// topology role.
func IsCoordinatorSession(sess *api.Session) bool {
	return sess != nil && agentdef.IsCoordinator(strings.TrimSpace(sess.AgentType))
}

// IsCoordinatorParent reports a root session that runs the coordinator. A root
// stored without an agent type runs the root agent, which is the coordinator.
func IsCoordinatorParent(sess *api.Session) bool {
	if sess == nil || sess.IsWorkerChild() {
		return false
	}
	return strings.TrimSpace(sess.AgentType) == "" || IsCoordinatorSession(sess)
}
