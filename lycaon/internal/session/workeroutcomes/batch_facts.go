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
	if len(WorkersNeedingCoordinator(history, since)) > 0 {
		return true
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
		env, ok := ParseMessageWorkerEnvelope(history[i])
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
	for _, w := range WorkersNeedingCoordinator(history, sinceIdx) {
		if w.Status == api.WorkerSummaryStatusFailed || w.Status == api.WorkerSummaryStatusCanceled {
			continue
		}
		return false
	}
	return true
}

// TerminalWorkerEnvelopesSince returns delivered worker completion envelopes
// since sinceIdx for evidence collection.
func TerminalWorkerEnvelopesSince(history []api.Message, sinceIdx int) []workercompletion.WorkerCompletionEnvelope {
	var out []workercompletion.WorkerCompletionEnvelope
	for i := sinceIdx; i < len(history); i++ {
		meta := history[i].WorkerSummary
		if meta == nil || (meta.Status != api.WorkerSummaryStatusComplete && meta.Status != api.WorkerSummaryStatusPartial) {
			continue
		}
		env, ok := ParseMessageWorkerEnvelope(history[i])
		if !ok {
			continue
		}
		out = append(out, env)
	}
	return out
}

func ParseMessageWorkerEnvelope(msg api.Message) (workercompletion.WorkerCompletionEnvelope, bool) {
	if msg.WorkerSummary == nil {
		return workercompletion.WorkerCompletionEnvelope{}, false
	}
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(msg.WorkerSummary.Envelope)
	if ok {
		env.JobID, env.ChildSessionID = msg.WorkerSummary.WorkerID, msg.WorkerSummary.ChildSessionID
	}
	return env, ok
}

func EnvelopeLegStatus(env workercompletion.WorkerCompletionEnvelope) string {
	if leg := strings.ToLower(strings.TrimSpace(env.Report.LegStatus)); leg != "" {
		return leg
	}
	return strings.ToLower(strings.TrimSpace(env.State))
}
