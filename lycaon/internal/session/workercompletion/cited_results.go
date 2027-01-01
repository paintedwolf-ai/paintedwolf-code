package workercompletion

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// SettleCitedResults separates what cited_results lists: results of the worker's
// settled rounds, given by earlier, and what the worker observed in this round,
// which the report already stands on. Anything else is refused.
func SettleCitedResults(cited, earlier []string, round []api.Message) (results, observed []string, err error) {
	settled := make(map[string]bool, len(earlier))
	for _, h := range earlier {
		settled[h] = true
	}
	own := roundObservationNames(round)
	var unknown []string
	for _, h := range cited {
		switch {
		case settled[h]:
			results = append(results, h)
		case own[h]:
			observed = append(observed, h)
		default:
			unknown = append(unknown, h)
		}
	}
	if len(unknown) == 0 {
		return results, observed, nil
	}
	return nil, nil, &toolrejection.ToolReject{Code: policycode.CompleteLegResultNotEarlier, Data: map[string]any{
		"unknown_cited_results": unknown,
		"earlier_results":       append([]string{}, earlier...),
	}}
}

// roundObservationNames holds every name the host gave the results of a round's
// calls: evidence handles, call IDs, receipt IDs and program IDs.
func roundObservationNames(round []api.Message) map[string]bool {
	names := map[string]bool{}
	for _, msg := range round {
		for _, handle := range msg.EvidenceHandles {
			names[handle] = true
		}
		result := msg.ToolResult
		if result == nil {
			continue
		}
		names[result.ToolCallID] = true
		if result.Invocation != nil {
			names[result.Invocation.ID] = true
		}
		if result.CommandProgram != nil {
			names[result.CommandProgram.ID] = true
		}
	}
	delete(names, "")
	return names
}
