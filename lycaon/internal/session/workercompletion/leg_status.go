package workercompletion

import (
	"slices"

	"github.com/lycaon/lycaon/pkg/api"
)

// A leg status is the worker's own verdict on its assignment, distinct from
// api.LegStatus, the host's record of the leg's execution. The set is closed;
// codegen-host-markers projects it into Den.
const (
	// LegStatusComplete: the assignment is done.
	LegStatusComplete = string(api.CompletionLegStatusComplete)
	// LegStatusPartial: some of the assignment landed; the rest is still open.
	LegStatusPartial = string(api.CompletionLegStatusPartial)
	// LegStatusBlocked: the worker could not proceed and needs a decision.
	LegStatusBlocked = string(api.CompletionLegStatusBlocked)
)

// legStatuses is the closed set, in escalating order of "needs attention".
var legStatuses = func() []string {
	values := api.AllCompletionLegStatusValues()
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = string(value)
	}
	return out
}()

// LegStatuses returns the closed set as a copy, so no caller reorders it.
func LegStatuses() []string {
	return append([]string(nil), legStatuses...)
}

// IsLegStatus reports whether status is a member of the closed set: the worker
// delivered its own verdict.
func IsLegStatus(status string) bool {
	return slices.Contains(legStatuses, status)
}
