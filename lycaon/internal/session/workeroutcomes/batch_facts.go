package workeroutcomes

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/pkg/api"
)

// BatchReadyForSynthesis checks every host wrapup gate.
func BatchReadyForSynthesis(state surface.ImplementSessionState, history []api.Message, snapshot progress.Snapshot, verifyRequired, verifyOK bool) bool {
	if !batchReadyIgnoringProgress(state, history, verifyRequired, verifyOK) {
		return false
	}
	return snapshot.AllTerminal()
}

// SynthesisBlockedOnlyByOpenProgress isolates the open-progress gate.
func SynthesisBlockedOnlyByOpenProgress(state surface.ImplementSessionState, history []api.Message, snapshot progress.Snapshot, verifyRequired, verifyOK bool) bool {
	if !batchReadyIgnoringProgress(state, history, verifyRequired, verifyOK) {
		return false
	}
	return !snapshot.AllTerminal() && !snapshot.Missing()
}

// batchReadyIgnoringProgress checks every gate except progress completion.
func batchReadyIgnoringProgress(state surface.ImplementSessionState, history []api.Message, verifyRequired, verifyOK bool) bool {
	since := api.UserIntentBoundary(history)
	if state.WorkersInFlight != 0 {
		return false
	}
	if len(state.PendingOverlayIDs) > 0 {
		return false
	}
	if OpenWorkerEnvelopeSince(history, since) {
		return false
	}
	if !terminalEnvelopesLegCompleteSince(history, since) {
		return false
	}
	if verifyRequired && !verifyOK {
		return false
	}
	return true
}

// OpenRepairSinceUserIntent reports unresolved worker or verification failures.
func OpenRepairSinceUserIntent(history []api.Message, verifyRepair bool) bool {
	since := api.UserIntentBoundary(history)
	for i := since; i < len(history); i++ {
		if summary := history[i].WorkerSummary; summary != nil &&
			(summary.Status == api.WorkerSummaryStatusPartial || summary.Status == api.WorkerSummaryStatusFailed) {
			return true
		}
	}
	for _, env := range TerminalWorkerEnvelopesSince(history, since) {
		leg := workercompletion.EffectiveLegStatus(env)
		if leg == workercompletion.LegStatusPartial || leg == workercompletion.LegStatusBlocked {
			return true
		}
	}
	return verifyRepair
}

// Only resumable states keep a worker envelope open.
var openWorkerEnvelopeStates = map[string]struct{}{
	string(api.WorkerSummaryStatusOpen):          {},
	string(api.WorkerSummaryStatusNeedsDecision): {},
	string(api.WorkerSummaryStatusHeld):          {},
}

// OpenWorkerEnvelopeSince reports worker states that block wrap-up.
func OpenWorkerEnvelopeSince(history []api.Message, sinceIdx int) bool {
	for i := sinceIdx; i < len(history); i++ {
		env, ok := workercompletion.ParseMessageEnvelope(history[i])
		if !ok {
			continue
		}
		state := strings.ToLower(strings.TrimSpace(env.State))
		if _, open := openWorkerEnvelopeStates[state]; open {
			return true
		}
	}
	return false
}

func terminalEnvelopesLegCompleteSince(history []api.Message, sinceIdx int) bool {
	for _, env := range TerminalWorkerEnvelopesSince(history, sinceIdx) {
		leg := workercompletion.EffectiveLegStatus(env)
		if leg != workercompletion.LegStatusComplete {
			return false
		}
	}
	return true
}

// TerminalWorkerEnvelopesSince returns worker completion envelopes since sinceIdx.
func TerminalWorkerEnvelopesSince(history []api.Message, sinceIdx int) []workercompletion.WorkerCompletionEnvelope {
	var out []workercompletion.WorkerCompletionEnvelope
	for i := sinceIdx; i < len(history); i++ {
		if !surface.TerminalWorkerCompletionMessage(history[i]) {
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
