package loopwake

import (
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// waitAlreadySatisfied returns a satisfied subscription without sleeping.
func waitAlreadySatisfied(status, reason string, triggerNames []string) (string, error) {
	conditions := make([]awaitstore.Condition, 0, len(triggerNames))
	for _, name := range triggerNames {
		if name != string(WaitTriggerTimer) {
			conditions = append(conditions, awaitstore.Condition{Kind: name})
		}
	}
	out, err := literaljson.Marshal(WaitToolResult{
		Status: status, Reason: reason, Conditions: conditions,
	})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func parseWaitResumeArg(v any) bool {
	resume, _ := v.(bool)
	return resume
}

// ParkedCompletionEndsCycle reports a call that parked its turn on the
// session's wait lease, as the host stamped it.
func ParkedCompletionEndsCycle(completion *api.ToolCompletion) bool {
	return completion != nil && completion.State == parkedState && completion.ResourceKind == waitResourceKind
}
