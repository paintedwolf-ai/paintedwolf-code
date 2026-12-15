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

func activityCallRoleFromObservability(role observability.CallRole) api.ActivityCallRole {
	switch role {
	case observability.CallRoleCoordinator:
		return api.ActivityCallRoleCoordinator
	case observability.CallRoleWorker:
		return api.ActivityCallRoleWorker
	case observability.CallRoleUtility:
		return api.ActivityCallRoleUtility
	case observability.CallRoleTool:
		return api.ActivityCallRoleTool
	case observability.CallRoleBackground:
		return api.ActivityCallRoleBackground
	default:
		return ""
	}
}

func stepReasonForActivity(step credentialStep) api.CredentialIndexingStepReason {
	if step.publication != nil || step.selectedScope == scopePublicationWait || step.producerReason == reasonPublicationWait {
		return api.CredentialIndexingStepReasonPublicationWait
	}
	switch step.producerReason {
	case reasonColdAdmit:
		return api.CredentialIndexingStepReasonColdAdmit
	case reasonCoverageExpired, reasonEpochGap, reasonResync, string(repochange.CauseWatcherResync), string(repochange.CauseDebounceCollapse):
		return api.CredentialIndexingStepReasonCoverageRepair
	}
	if step.coverageCause == "root_identity_lost" || step.coverageCause == "transient_repair" || step.coverageCause == "expired" {
		return api.CredentialIndexingStepReasonCoverageRepair
	}
	if step.full || step.selectedScope == scopeWholeWalk {
		return api.CredentialIndexingStepReasonFullRefresh
	}
	return api.CredentialIndexingStepReasonDeltaRefresh
}

// show opens the lease, or refreshes it when the counts or step moved forward.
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
			Role:       activityCallRoleFromObservability(id.Role),
			LocalPhase: api.ActivityLocalPhaseCredentialWait,
		}
	} else {
		prev := a.event.Indexing
		if prev != nil {
			if prev.StepSequence > 0 && progress.StepSequence > 0 && progress.StepSequence < prev.StepSequence {
				return
			}
			if progress.CumulativeDirectoriesVisited < prev.CumulativeDirectoriesVisited {
				progress.CumulativeDirectoriesVisited = prev.CumulativeDirectoriesVisited
			}
			if progress.CumulativeCredentialFilesRead < prev.CumulativeCredentialFilesRead {
				progress.CumulativeCredentialFilesRead = prev.CumulativeCredentialFilesRead
			}
			if *prev == progress {
				return
			}
		}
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
