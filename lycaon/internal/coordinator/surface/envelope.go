package surface

import (
	"encoding/xml"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskEnvelopeAttributes parses the declared task envelope element without
// inferring state from surrounding assistant prose.
func TaskEnvelopeAttributes(content string) (map[string]string, bool) {
	decoder := xml.NewDecoder(strings.NewReader(strings.TrimSpace(content)))
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return nil, false
		}
		if err != nil {
			return nil, false
		}
		start, ok := token.(xml.StartElement)
		if !ok || start.Name.Local != "task" {
			continue
		}
		attrs := make(map[string]string, len(start.Attr))
		for _, attr := range start.Attr {
			attrs[attr.Name.Local] = strings.TrimSpace(attr.Value)
		}
		return attrs, true
	}
}

const (
	HostLoopWakeSentinel = "[host:loop-wake]"
	// SurfaceImplementDispatch chains task() after read scouts or an idle implementer batch.
	SurfaceImplementDispatch = "implement_dispatch"
	// SurfaceImplementOverlayPromote waits for an explicit overlay decision.
	SurfaceImplementOverlayPromote = "implement_overlay_promote"
	// SurfaceImplementOverlayReview reviews and lands results while sibling workers run.
	SurfaceImplementOverlayReview = "implement_overlay_review"
	// SurfaceImplementPark is host-cycle orchestration while sibling workers are still in flight.
	SurfaceImplementPark = "implement_park"
)

// IsOverlayAdjudication reports whether surfaceID is an overlay review or promotion surface.
func IsOverlayAdjudication(surfaceID string) bool {
	switch strings.TrimSpace(surfaceID) {
	case SurfaceImplementOverlayPromote, SurfaceImplementOverlayReview:
		return true
	default:
		return false
	}
}

// SurfaceAdmitsProductWrites reports whether a coordinator surface's write scope admits product paths.
func SurfaceAdmitsProductWrites(surfaceID string) bool {
	return strings.TrimSpace(surfaceID) == toolcontract.SurfaceImplementInvestigate
}

// ImplementSessionState carries host worker-cycle facts for coordinator surface selection.
type ImplementSessionState struct {
	// PendingOverlayIDs lists write-worker jobs awaiting integration.
	PendingOverlayIDs []string
	// PendingOverlayPaths lists observed changes in pending overlays.
	PendingOverlayPaths []string
	WorkersInFlight     int
	WorkersAsking       int
	// WorkersUnread is why the worker facts are not known; they are then no
	// evidence of an idle coordinator.
	WorkersUnread error
	// WorkerGeneration carries the observed durable monotonic parent generation.
	WorkerGeneration int64
	// HasWakeablePendingOverlay is true when a worker with no round running or
	// queued has open changes waiting to land (including earlier parts).
	HasWakeablePendingOverlay bool
	WorkersInFlight           int
	WorkersAsking             int
	// WorkersDelivered counts workers whose result awaits the coordinator.
	WorkersDelivered int
	// DeliveredJobIDs lists the result job IDs for delivered workers awaiting the coordinator.
	DeliveredJobIDs []string
	// BatchPhase and BatchSeq mirror the host batch state.
	BatchPhase string
	BatchSeq   int
	// WorkflowUnread is why BatchPhase, BatchSeq and PendingUserInput are not known.
	WorkflowUnread error
	// PendingUserInput blocks dispatch while human input is pending.
	PendingUserInput bool
	// WrapupGatesLoaded confirms the synthesis gates were computed.
	WrapupGatesLoaded bool
	// BatchReadyForSynthesis is true when every synthesis gate holds.
	BatchReadyForSynthesis bool
	// OpenRepairSinceUserIntent is true when a failed or partial worker leg needs repair.
	OpenRepairSinceUserIntent bool
	// WorkersNeedingCoordinatorNames lists the names of workers that currently
	// need the coordinator (derived from worker records, decision 064).
	WorkersNeedingCoordinatorNames []string
	// FinishedWorkerJobs lists the workers that delivered a result and stopped.
	FinishedWorkerJobs []FinishedWorkerJob
	// VerifyUnverified marks an exhausted verification budget without a pass.
	VerifyUnverified bool
	// VerifyCommand is the project's declared test command.
	VerifyCommand string
	// ProgressOpenCount counts open blocking checklist rows.
	ProgressOpenCount int
	// ProgressMissing is true when the root session has no checklist rows yet.
	ProgressMissing bool
	// ProgressSnapshot is the current stored checklist and revision.
	ProgressSnapshot string
	// ProgressGatedToolAttemptedSinceIntent includes rejected attempts.
	ProgressGatedToolAttemptedSinceIntent bool
}

// HostLoopWakeTurn reports an explicitly tagged host loop re-entry.
func HostLoopWakeTurn(history []api.Message) bool {
	for _, msg := range history[api.UserIntentBoundary(history):] {
		if msg.Role == api.MessageRoleUser && msg.Kind == api.MessageKindHostLoopWake {
			return true
		}
	}
	return false
}

// WorkerTaskFinishedTurn reports the catalog anchor on the current host turn.
func WorkerTaskFinishedTurn(history []api.Message) bool {
	for _, msg := range history[api.UserIntentBoundary(history):] {
		if msg.Role == api.MessageRoleUser && msg.Kind == api.MessageKindHostKick && msg.HostSignalID == anchor.WorkerTaskFinished.String() {
			return true
		}
	}
	return false
}

// HostCycleTurn reports loop-wake or worker-task-finished host turns.
func HostCycleTurn(history []api.Message) bool {
	return HostLoopWakeTurn(history) || WorkerTaskFinishedTurn(history)
}

// FinishedWorkerJob is the latest job of a worker that delivered a result and
// has no round running or queued, as the worker records say.
type FinishedWorkerJob struct {
	JobID     string
	AgentType string
}

// finishedWorkerSince returns the newest finished job the transcript reports at
// or after sinceIdx.
func finishedWorkerSince(history []api.Message, sinceIdx int, finished []FinishedWorkerJob) (FinishedWorkerJob, bool) {
	for i := len(history) - 1; i >= max(sinceIdx, 0); i-- {
		if history[i].WorkerSummary == nil {
			continue
		}
		jobID := strings.TrimSpace(history[i].WorkerSummary.WorkerID)
		at := slices.IndexFunc(finished, func(job FinishedWorkerJob) bool { return job.JobID == jobID })
		if at >= 0 {
			return finished[at], true
		}
	}
	return FinishedWorkerJob{}, false
}

// settledNonContinuingSummary reports whether msg is the finished summary of a
// worker that does not carry on after it.
func settledNonContinuingSummary(msg api.Message) bool {
	meta := msg.WorkerSummary
	return meta != nil && meta.Status.IsFinished() && !api.WorkerCarriesOn(meta.NextRound, meta.NextRefused)
}

// LatestTerminalWorkerAgentType returns agent_type from the newest settled
// non-continuing worker summary.
func LatestTerminalWorkerAgentType(history []api.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if !settledNonContinuingSummary(history[i]) {
			continue
		}
		if agentType := strings.TrimSpace(history[i].WorkerSummary.AgentType); agentType != "" {
			return agentType
		}
		return ""
	}
	return ""
}

// TerminalWorkerCompletionSince finds a settled non-continuing worker summary
// after sinceIdx.
func TerminalWorkerCompletionSince(history []api.Message, sinceIdx int) bool {
	for i := sinceIdx; i < len(history); i++ {
		if settledNonContinuingSummary(history[i]) {
			return true
		}
	}
	return false
}
