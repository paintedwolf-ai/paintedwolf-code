package loopwake

import (
	"github.com/lycaon/lycaon/pkg/api"
)

// ParkedCompletionEndsCycle reports a call that parked its turn on the
// session's wait lease, as the host stamped it.
func ParkedCompletionEndsCycle(completion *api.ToolCompletion) bool {
	return completion != nil && completion.State == parkedState && completion.ResourceKind == waitResourceKind
}
