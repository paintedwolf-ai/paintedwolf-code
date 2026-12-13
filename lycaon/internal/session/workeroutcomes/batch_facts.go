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
	if state.WorkerReadUnknown || state.WorkersInFlight != 0 {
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
		if entry.summary != nil {
			if entry.summary.Status == api.WorkerSummaryStatusPartial || entry.summary.Status == api.WorkerSummaryStatusFailed {
				return true
			}
		}
		if entry.hasEnvelope && surface.TerminalWorkerCompletionMessage(entry.msg) {
			leg := EnvelopeLegStatus(entry.env)
			if leg == "partial" || leg == "blocked" {
				return true
			}
		}
	}
	return false
}

// Only resumable states keep a worker envelope open.
var openWorkerEnvelopeStates = map[string]struct{}{
	string(api.WorkerSummaryStatusOpen):          {},
	string(api.WorkerSummaryStatusNeedsDecision): {},
	string(api.WorkerSummaryStatusHeld):          {},
}

// OpenWorkerEnvelopeSince reports worker states whose latest effective envelope
// since sinceIdx remains open and blocks wrap-up.
func OpenWorkerEnvelopeSince(history []api.Message, sinceIdx int) bool {
	for _, entry := range latestWorkerSummariesSince(history, sinceIdx) {
		if !entry.hasEnvelope {
			continue
		}
		state := strings.ToLower(strings.TrimSpace(entry.env.State))
		if _, open := openWorkerEnvelopeStates[state]; open {
			return true
		}
	}
	return false
}

func terminalEnvelopesLegCompleteSince(history []api.Message, sinceIdx int) bool {
	for _, entry := range latestWorkerSummariesSince(history, sinceIdx) {
		if !entry.hasEnvelope || !surface.TerminalWorkerCompletionMessage(entry.msg) {
			continue
		}
		leg := EnvelopeLegStatus(entry.env)
		if leg != "complete" {
			return false
		}
	}
	return true
}

type latestWorkerEntry struct {
	key         string
	msg         api.Message
	summary     *api.WorkerSummaryMeta
	env         workercompletion.WorkerCompletionEnvelope
	hasEnvelope bool
}

// latestWorkerSummariesSince folds the latest effective worker summary per
// assignment (keyed by child session ID, falling back to job/worker ID) so a
// later complete round supersedes an older partial round for the same worker.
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
		env, hasEnv := ParseMessageWorkerEnvelope(msg)
		key := assignmentKey(msg.WorkerSummary, env, i)
		entry := latestWorkerEntry{
			key:         key,
			msg:         msg,
			summary:     msg.WorkerSummary,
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

func assignmentKey(meta *api.WorkerSummaryMeta, env workercompletion.WorkerCompletionEnvelope, fallbackIdx int) string {
	if meta != nil {
		if id := strings.TrimSpace(meta.ChildSessionID); id != "" {
			return "child:" + id
		}
		if id := strings.TrimSpace(meta.WorkerID); id != "" {
			return "worker:" + id
		}
	}
	if id := strings.TrimSpace(env.ChildSessionID); id != "" {
		return "child:" + id
	}
	if id := strings.TrimSpace(env.JobID); id != "" {
		return "job:" + id
	}
	return strings.Repeat("#", fallbackIdx+1)
}

// TerminalWorkerEnvelopesSince returns worker completion envelopes since sinceIdx.
func TerminalWorkerEnvelopesSince(history []api.Message, sinceIdx int) []workercompletion.WorkerCompletionEnvelope {
	var out []workercompletion.WorkerCompletionEnvelope
	for i := sinceIdx; i < len(history); i++ {
		if !surface.TerminalWorkerCompletionMessage(history[i]) {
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
