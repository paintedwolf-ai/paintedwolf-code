package toolpresentation

import (
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// SanitizeForCoordinator optionally cleans coordinator-visible tool results.
func SanitizeForCoordinator(sess *api.Session, toolName, output string) string {
	if !surface.IsCoordinatorParent(sess) {
		return output
	}
	if toolcontract.IsClass(toolName, toolcontract.ClassTaskDispatch) {
		return guidance.StripHostBlocks(output)
	}
	return output
}
