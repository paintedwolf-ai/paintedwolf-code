package workeroutcomes

import (
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// BatchReadyForSynthesis checks every host wrapup gate using worker records.
func BatchReadyForSynthesis(state surface.ImplementSessionState, rounds []WorkerRoundFact, snapshot progress.Snapshot, verifyRequired, verifyOK bool) bool {
	if !batchReadyIgnoringProgress(state, rounds, verifyRequired, verifyOK) {
		return false
	}
	return snapshot.AllTerminal()
}

// batchReadyIgnoringProgress checks every gate except progress completion.
func batchReadyIgnoringProgress(state surface.ImplementSessionState, rounds []WorkerRoundFact, verifyRequired, verifyOK bool) bool {
	if state.WorkerReadUnknown || state.WorkersInFlight != 0 {
		return false
	}
	if len(state.PendingOverlayIDs) > 0 {
		return false
	}
	for _, w := range DeriveWorkerOutcomes(rounds) {
		if w.HasUnsettledRound {
			return false
		}
		if !w.Closed && w.HasOpenChanges {
			return false
		}
		if w.NeedsCoordinator {
			return false
		}
	}
	if verifyRequired && !verifyOK {
		return false
	}
	return true
}

// OpenRepair reports unresolved worker needs (from worker records, with no
// user-message boundary) or verification failures.
func OpenRepair(rounds []WorkerRoundFact, verifyRepair bool) bool {
	if len(WorkersNeedingCoordinator(rounds)) > 0 {
		return true
	}
	return verifyRepair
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
