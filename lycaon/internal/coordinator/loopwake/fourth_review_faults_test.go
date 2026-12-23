package loopwake

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

// Fourth-review fault 7b: Earlier unlanded part counts in hasWakeablePendingOverlay
// once the worker has no round running or queued.
func TestFourthReview_HasWakeablePendingOverlayCountsEarlierPartAfterFinish(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "implement"},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerRecordID: "w-1",
				WorkerID:       "job-1",
				Round:          1,
				NextRound:      2,
				Status:         api.WorkerSummaryStatusPartial,
			},
		},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerRecordID: "w-1",
				WorkerID:       "job-2",
				Round:          2,
				Status:         api.WorkerSummaryStatusComplete,
			},
		},
	}
	state := surface.ImplementSessionState{
		WorkersInFlight:   0,
		PendingOverlayIDs: []string{"job-1"},
	}
	if !hasWakeablePendingOverlay(history, state) {
		t.Fatal("hasWakeablePendingOverlay = false, want true when worker finished and earlier part overlay is still pending")
	}
}
