package loopwake

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

// I29 (PR 1): A continuing part's pending overlay must not make an activity
// timer or non-worker wake actionable while the worker's next round is in flight.
func TestHostWakeActionableIgnoresContinuingPartPendingOverlay(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "implement feature"},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID:       "job-part-1",
				WorkerRecordID: "w-1",
				Round:          1,
				NextRound:      2,
				Status:         api.WorkerSummaryStatusPartial,
			},
		},
	}
	state := surface.ImplementSessionState{
		WorkersInFlight:   1,
		PendingOverlayIDs: []string{"job-part-1"},
	}
	if HostWakeActionableFromHistory(history, state) {
		t.Fatal("continuing part pending overlay must not make host wake actionable")
	}

	// Once a completed or refused job has a pending overlay, it IS actionable.
	state.PendingOverlayIDs = []string{"job-part-1", "job-final"}
	state.HasWakeablePendingOverlay = true
	if !HostWakeActionableFromHistory(history, state) {
		t.Fatal("completed job pending overlay must make host wake actionable")
	}
}
