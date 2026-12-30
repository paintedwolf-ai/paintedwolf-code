package workeroutcomes

import (
	"strconv"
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

// batchReadyIgnoringProgress checks every gate except progress completion.
func batchReadyIgnoringProgress(state surface.ImplementSessionState, history []api.Message, verifyRequired, verifyOK bool) bool {
	since := api.UserIntentBoundary(history)
	if state.WorkersUnread != nil || state.WorkersInFlight != 0 {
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

// OpenRepairSinceUserIntent reports unresolved worker or verification failures,
// folding the latest effective outcome per assignment so a later complete round
// supersedes an earlier partial or failed round for the same worker.
func OpenRepairSinceUserIntent(history []api.Message, verifyRepair bool) bool {
	if verifyRepair {
		return true
	}
	since := api.UserIntentBoundary(history)
	for _, entry := range latestWorkerSummariesSince(history, since) {
		if entry.msg.WorkerSummary.Status == api.WorkerSummaryStatusPartial || entry.msg.WorkerSummary.Status == api.WorkerSummaryStatusFailed {
			return true
		}
		if entry.hasEnvelope && surface.TerminalWorkerCompletionMessage(entry.msg) {
			leg := workercompletion.EffectiveLegStatus(entry.env)
			if leg == workercompletion.LegStatusPartial || leg == workercompletion.LegStatusBlocked {
				return true
			}
		}
	}
	return false
}

// OpenWorkerEnvelopeSince reports worker states whose latest effective envelope
// since sinceIdx remains open and blocks wrap-up.
func OpenWorkerEnvelopeSince(history []api.Message, sinceIdx int) bool {
	for _, entry := range latestWorkerSummariesSince(history, sinceIdx) {
		if !entry.hasEnvelope {
			continue
		}
		switch api.WorkerSummaryStatus(entry.env.State) {
		case api.WorkerSummaryStatusOpen, api.WorkerSummaryStatusNeedsDecision, api.WorkerSummaryStatusHeld:
			return true
		case api.WorkerSummaryStatusComplete, api.WorkerSummaryStatusPartial, api.WorkerSummaryStatusFailed, api.WorkerSummaryStatusCanceled:
			continue
		}
	}
	return false
}

func terminalEnvelopesLegCompleteSince(history []api.Message, sinceIdx int) bool {
	for _, entry := range latestWorkerSummariesSince(history, sinceIdx) {
		if !entry.hasEnvelope || !surface.TerminalWorkerCompletionMessage(entry.msg) {
			continue
		}
		leg := workercompletion.EffectiveLegStatus(entry.env)
		if leg != workercompletion.LegStatusComplete {
			return false
		}
	}
	return true
}

type latestWorkerEntry struct {
	msg         api.Message
	env         workercompletion.WorkerCompletionEnvelope
	hasEnvelope bool
}

// latestWorkerSummariesSince folds the latest effective worker summary per
// assignment (keyed by child session ID, falling back to worker ID or message
// index) so a later complete round supersedes an older partial round for the
// same worker.
func latestWorkerSummariesSince(history []api.Message, sinceIdx int) []latestWorkerEntry {
	if sinceIdx < 0 {
		sinceIdx = 0
	}
	byKey := make(map[string]int)
	var out []latestWorkerEntry
	for i := sinceIdx; i < len(history); i++ {
		msg := history[i]
		if msg.WorkerSummary == nil {
			continue
		}
		env, hasEnv := workercompletion.ParseMessageEnvelope(msg)
		key := assignmentKey(msg.WorkerSummary, i)
		entry := latestWorkerEntry{
			msg:         msg,
			env:         env,
			hasEnvelope: hasEnv,
		}
		if idx, exists := byKey[key]; exists {
			out[idx] = entry
		} else {
			byKey[key] = len(out)
			out = append(out, entry)
		}
	}
	return out
}

func assignmentKey(meta *api.WorkerSummaryMeta, fallbackIdx int) string {
	if id := strings.TrimSpace(meta.ChildSessionID); id != "" {
		return "child:" + id
	}
	if id := strings.TrimSpace(meta.WorkerID); id != "" {
		return "worker:" + id
	}
	return "#" + strconv.Itoa(fallbackIdx)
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
