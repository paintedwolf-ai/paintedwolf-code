package workeroutcomes

import (
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// BatchReadyForSynthesis checks every host wrapup gate against the reading state came from.
func BatchReadyForSynthesis(state surface.ImplementSessionState, reading ParentReading, snapshot progress.Snapshot, verifyRequired, verifyOK bool) bool {
	if !batchReadyIgnoringProgress(state, reading, verifyRequired, verifyOK) {
		return false
	}
	return snapshot.AllTerminal()
}

// batchReadyIgnoringProgress checks every gate except progress completion.
func batchReadyIgnoringProgress(state surface.ImplementSessionState, reading ParentReading, verifyRequired, verifyOK bool) bool {
	if state.WorkersUnread != nil || state.WorkersInFlight != 0 {
		return false
	}
	if len(state.PendingOverlayIDs) > 0 {
		return false
	}
	for _, w := range reading.Workers {
		if w.roundOpen() || w.Need.NeedsCoordinator {
			return false
		}
		if !w.Closed && w.Overlay == OverlayPending {
			return false
		}
	}
	if verifyRequired && !verifyOK {
		return false
	}
	return true
}

// OpenRepair reports a worker that needs its coordinator, or a verification failure.
func OpenRepair(reading ParentReading, verifyRepair bool) bool {
	return verifyRepair || len(reading.WorkersNeedingCoordinator()) > 0
}

// TerminalWorkerEnvelopesSince returns delivered worker completion envelopes
// since sinceIdx for evidence collection.
func TerminalWorkerEnvelopesSince(history []api.Message, sinceIdx int) []workercompletion.WorkerCompletionEnvelope {
	var out []workercompletion.WorkerCompletionEnvelope
	for i := sinceIdx; i < len(history); i++ {
		meta := history[i].WorkerSummary
		if meta == nil || !meta.Status.IsFinished() {
			continue
		}
		env, ok := workercompletion.ParseMessageEnvelope(history[i])
		if !ok {
			continue
		}
		out = append(out, env)
	}
	return out
}
