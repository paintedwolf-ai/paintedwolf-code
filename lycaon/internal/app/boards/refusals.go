package boards

import (
	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/overlayplan"
)

// refusals names the jobs whose results the host would not land as they stand,
// and those that are yet to be judged.
func refusals(plan overlayplan.Plan) (refused map[string]agentpresence.Refusal, unknown []string) {
	refused = map[string]agentpresence.Refusal{}
	for _, entry := range plan.Entries {
		held, conflicts, known := entry.Outlook()
		if !known {
			unknown = append(unknown, entry.JobID)
			continue
		}
		if !held {
			continue
		}
		var refusal agentpresence.Refusal
		for _, path := range conflicts {
			refusal.Conflicts = append(refusal.Conflicts, agentpresence.Target{RootID: path.RootID, Path: path.Rel})
		}
		refused[entry.JobID] = refusal
	}
	return refused, unknown
}
