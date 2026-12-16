package sessions

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// credentialWaitShown is how long a session waits before the wait is shown,
// and the shortest interval between progress refreshes.
const credentialWaitShown = time.Second

type activityPublisher interface {
	PublishActivity(ctx context.Context, projectIDOrDir, sessionID string, ev api.ActivityEvent)
}

// credentialWaitActivity is one session's indexing_credentials lease on one root.
type credentialWaitActivity struct {
	index    *credentialIndex
	wait     tools.CredentialWait
	root     *credentialRoot
	event    *api.ActivityEvent
	finished bool
}

func newCredentialWaitActivity(index *credentialIndex, wait tools.CredentialWait, root *credentialRoot) *credentialWaitActivity {
	if index == nil || index.events == nil || wait.SessionID == "" {
		return nil
	}
	return &credentialWaitActivity{index: index, wait: wait, root: root}
}

func stepReasonForActivity(step credentialStep) api.CredentialIndexingStepReason {
	switch {
	case step.publication != nil || step.selectedScope == scopePublicationWait:
		return api.CredentialIndexingStepReasonPublicationWait
	case step.producerReason == reasonColdAdmit:
		return api.CredentialIndexingStepReasonColdAdmit
	case step.producerReason.repairsCoverage() || step.coverageCause.repairsCoverage():
		return api.CredentialIndexingStepReasonCoverageRepair
	case step.full || step.selectedScope == scopeWholeWalk:
		return api.CredentialIndexingStepReasonFullRefresh
	default:
		return api.CredentialIndexingStepReasonDeltaRefresh
	}
}

// repairsCoverage reports whether the producer only exists because coverage
// was lost, expired or could not be proven.
func (r credentialProducerReason) repairsCoverage() bool {
	switch r {
	case reasonCoverageExpired, reasonEpochGap, reasonResync,
		credentialProducerReason(repochange.CauseWatcherResync), credentialProducerReason(repochange.CauseDebounceCollapse):
		return true
	case reasonNone, reasonColdAdmit, reasonFullRequested, reasonEpochMismatch, reasonWatcherEvent, reasonMutationEvent,
		reasonGitHostEvent, reasonTTLEvent, reasonIndexOnly, reasonHeadMoved, reasonPublicationWait, reasonPendingOverflow,
		reasonUnknown, credentialProducerReason(repochange.CauseOpeningBind),
		credentialProducerReason(repochange.CauseCoverageResync), credentialProducerReason(repochange.CauseMutationResync),
		credentialProducerReason(repochange.CauseWatcherOverflow), credentialProducerReason(repochange.CauseWatcherDrop),
		credentialProducerReason(repochange.CauseMixed):
		return false
	}
	panic("unclassified credential producer reason " + string(r))
}

// repairsCoverage reports whether the cause is a repair of lost or expired
// coverage rather than ordinary change.
func (c credentialStepCause) repairsCoverage() bool {
	switch c {
	case causeExpired, causeTransientRepair, causeRootIdentityLost:
		return true
	case causeNone, causeCold, causeGap, causeOverflow, causeResync, causeFullRequested, causeDeliberateRetry, causeProbeRecovered, causeCredentialDelta,
		causeWorktreeDelta, causeIndexOnly, causeHeadCovered, causeOpeningSuppressed, causeIrrelevantContent, causePublicationWait:
		return false
	}
	panic("unclassified credential step cause " + string(c))
}

// show opens the lease, or refreshes it when the counts or step changed. The
// publisher rejects progress older than what it already holds.
func (a *credentialWaitActivity) show(ctx context.Context) {
	if a == nil || a.finished {
		return
	}
	progress := a.progress()
	if a.event == nil {
		id := observability.CallIdentityFromContext(ctx)
		a.event = &api.ActivityEvent{
			ActivityID: uuid.NewString(),
			SessionID:  a.wait.SessionID,
			Kind:       api.ActivityKindIndexingCredentials,
			Status:     api.ActivityStatusActive,
			StartedAt:  a.index.now().UTC(),
			TurnID:     strings.TrimSpace(id.TurnID),
			AttemptID:  strings.TrimSpace(id.AttemptID),
			CallID:     strings.TrimSpace(id.CallID),
			Role:       id.Role.Activity(),
			LocalPhase: api.ActivityLocalPhaseCredentialWait,
		}
	} else if prev := a.event.Indexing; prev != nil && *prev == progress {
		return
	}
	a.event.Indexing = &progress
	a.index.events.PublishActivity(ctx, a.wait.ProjectID, a.wait.SessionID, *a.event)
}

// finish closes a shown lease, including after the waiter is cancelled, errored, or withdrawn.
func (a *credentialWaitActivity) finish(ctx context.Context) {
	if a == nil || a.finished {
		return
	}
	a.finished = true
	if a.event == nil {
		return
	}
	a.event.Status = api.ActivityStatusDone
	a.index.events.PublishActivity(context.WithoutCancel(ctx), a.wait.ProjectID, a.wait.SessionID, *a.event)
}

func clampUint64ToInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

func (a *credentialWaitActivity) progress() api.CredentialIndexingProgress {
	a.index.mu.Lock()
	label := a.root.label
	stepSeq := clampUint64ToInt64(a.root.trace.stepSeq)
	stepReason := a.root.activeStepReason
	if stepReason == "" && !a.root.ready && a.root.passes == 0 {
		stepReason = api.CredentialIndexingStepReasonColdAdmit
	}
	a.index.mu.Unlock()
	return api.CredentialIndexingProgress{
		RootID:                        a.root.id,
		RootLabel:                     label,
		DirectoriesVisited:            int(a.root.directories.Load()),
		CredentialFilesRead:           int(a.root.credentialFiles.Load()),
		StepReason:                    stepReason,
		StepSequence:                  stepSeq,
		CumulativeDirectoriesVisited:  a.root.counts.totalDirectories.Load(),
		CumulativeCredentialFilesRead: a.root.counts.totalCandidateOpens.Load(),
	}
}
