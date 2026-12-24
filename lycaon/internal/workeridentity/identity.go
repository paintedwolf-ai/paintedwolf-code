package workeridentity

import (
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// keyNamespace is the fixed UUIDv5 namespace for worker workspace keys.
var keyNamespace = uuid.MustParse("4f8a2b1c-9e3d-4c7a-8b5f-1a6e9d2c7f3b")

// WorkspaceKey derives the stable UUIDv5 key for a worker workspace within a project.
func WorkspaceKey(projectID, workerRecordID, jobID string) string {
	id := strings.TrimSpace(workerRecordID)
	if id == "" {
		id = strings.TrimSpace(jobID)
	}
	return uuid.NewSHA1(keyNamespace, []byte(strings.TrimSpace(projectID)+":"+id)).String()
}

// LaneName names one generation of a worker's workspace lane.
func LaneName(workerRecordID string, generation int64) string {
	return strings.TrimSpace(workerRecordID) + "." + strconv.FormatInt(generation, 10)
}

// IsLane reports whether name is one of a worker's lanes.
func IsLane(workerRecordID, name string) bool {
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return false
	}
	generation, err := strconv.ParseInt(name[i+1:], 10, 64)
	return err == nil && strings.TrimSpace(workerRecordID) != "" && name == LaneName(workerRecordID, generation)
}

// DisplayLabel prefers the roster name, then the agent type and stable workspace key.
func DisplayLabel(workerName, agentType, workspaceKey string) string {
	if name := strings.TrimSpace(workerName); name != "" {
		return name
	}
	if agent := strings.TrimSpace(agentType); agent != "" {
		return agent
	}
	if len(workspaceKey) >= 8 {
		return "worker-" + workspaceKey[:8]
	}
	return "worker"
}
