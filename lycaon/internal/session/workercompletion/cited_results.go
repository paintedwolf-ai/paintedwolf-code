package workercompletion

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workertools "github.com/lycaon/lycaon/internal/tools/native/workercontrol"
)

// CheckCitedResults admits cited_results only from earlier, the handles of
// the worker's settled rounds.
func CheckCitedResults(cited, earlier []string) error {
	known := make(map[string]bool, len(earlier))
	for _, h := range earlier {
		known[h] = true
	}
	var unknown []string
	for _, h := range cited {
		if !known[h] {
			unknown = append(unknown, h)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	return &toolrejection.ToolReject{Code: policycode.CompleteLegResultNotEarlier, Data: map[string]any{
		"tool": workertools.CompleteLegTool, "unknown_cited_results": unknown,
		"earlier_results": append([]string{}, earlier...),
	}}
}
