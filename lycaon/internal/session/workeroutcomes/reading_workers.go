package workeroutcomes

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/workerops/observation"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func buildRecordWorkerReading(
	ctx context.Context,
	req ReadParentRequest,
	actor workerrecords.Actor,
	projectID, parentID string,
	w workerrecords.Worker,
	summary workerrecords.StateSummary,
	pendingDeliveryByJob map[string]api.WorkerTask,
	pendingOverlayByJob map[string]api.WorkerTask,
) (WorkerReading, error) {
	snap, err := stateReader(req).Observe(ctx, actor, w, summary, nil)
	if err != nil {
		return WorkerReading{}, err
	}
	f, view, latestJob := snap.Facts, snap.View, snap.LatestJob
	wr := WorkerReading{
		Key: WorkerRoundKey{
			ProjectID:            projectID,
			CoordinatorSessionID: parentID,
			WorkerID:             w.ID,
			WorkerName:           w.Name,
		},
		ChildSessionID:   w.ChildSessionID,
		AgentType:        w.AgentType,
		ScopeMode:        api.TaskScopeMode(w.ScopeMode),
		Role:             f.Role,
		State:            view.State,
		Reason:           view.Reason,
		Ops:              append([]workerstate.Operation(nil), view.Ops...),
		RecoveryRequired: f.Recovery,
		Closed:           f.Closed || f.SessionUnusable,
		Planned:          f.Planned,
		Reusable:         view.Admits(workerstate.OpInstruct),
	}

	if summary.LatestRound != nil {
		wr.Key.Ordinal = summary.LatestRound.Ordinal
		wr.Key.JobID = summary.LatestRound.JobID
		if summary.LatestRound.ResultID != "" {
			wr.ResultID = summary.LatestRound.ResultID
		}
		if latestJob != nil {
			wr.job = latestJob
			wr.JobStatus = latestJob.Status
			wr.ScopeMode = latestJob.EffectiveScope().Mode
			wr.Isolated = latestJob.EffectiveScope().IsWrite() && strings.TrimSpace(latestJob.WorkspaceRoot) != ""
			wr.OutcomeStatus = outcomeStatusFromJob(*latestJob)
		}
	}

	if f.Latest != nil {
		wr.DecisionPending = f.Latest.DecisionPending
		wr.ApprovalWait = f.Latest.ApprovalWait
		wr.Parked = f.Latest.Parked
		wr.Queued = f.Latest.Queued
		if f.Latest.Held {
			wr.Prerequisite = resolvePrerequisiteState(latestJob)
		}
	}

	for _, jobID := range summary.UnaccountedJobs {
		if id := strings.TrimSpace(jobID); id != "" && !slices.Contains(wr.UnaccountedJobs, id) {
			wr.UnaccountedJobs = append(wr.UnaccountedJobs, id)
		}
	}
	if summary.LatestResult != nil {
		if wr.ResultID == "" {
			wr.ResultID = summary.LatestResult.ResultID
		}
		wr.LatestResultJobID = strings.TrimSpace(summary.LatestResult.JobID)
		wr.LatestResultOrdinal = summary.LatestResult.Ordinal
		latestAccounted := summary.LatestResultDisp.AccountedAt != ""
		if !latestAccounted && summary.LatestResult.SettledAt != "" {
			if id := wr.LatestResultJobID; id != "" && !slices.Contains(wr.UnaccountedJobs, id) {
				wr.UnaccountedJobs = append(wr.UnaccountedJobs, id)
			}
		}
		wr.Accounted = latestAccounted && len(wr.UnaccountedJobs) == 0
		if wr.OutcomeStatus == "" && snap.LatestResultJob != nil {
			wr.OutcomeStatus = outcomeStatusFromJob(*snap.LatestResultJob)
		}
	}
	sort.Strings(wr.UnaccountedJobs)
	wr.Unaccounted = len(wr.UnaccountedJobs) > 0

	wr.Overlay = resolveOverlayDisposition(f, summary, latestJob, pendingOverlayByJob)
	wr.markPending(summary.LatestChangedSettled, pendingDeliveryByJob, pendingOverlayByJob)
	return wr, nil
}

// markPending adds the jobs whose outcome is undelivered or whose changes wait for a decision: the
// latest round's, and those of changed, the latest settled round with changes.
func (wr *WorkerReading) markPending(changed *workerrecords.Round, pendingDeliveryByJob, pendingOverlayByJob map[string]api.WorkerTask) {
	if wr.Key.JobID != "" {
		if _, ok := pendingDeliveryByJob[wr.Key.JobID]; ok {
			wr.DeliveryOutstanding = true
			wr.PendingDeliveryJobs = append(wr.PendingDeliveryJobs, wr.Key.JobID)
		}
		if _, ok := pendingOverlayByJob[wr.Key.JobID]; ok {
			wr.PendingOverlayJobs = append(wr.PendingOverlayJobs, wr.Key.JobID)
			wr.Overlay = OverlayPending
		}
	}
	if changed != nil && changed.JobID != "" && changed.JobID != wr.Key.JobID {
		if _, pending := pendingOverlayByJob[changed.JobID]; pending {
			wr.PendingOverlayJobs = append(wr.PendingOverlayJobs, changed.JobID)
			wr.Overlay = OverlayPending
		}
	}
	sort.Strings(wr.PendingDeliveryJobs)
	sort.Strings(wr.PendingOverlayJobs)
}

func stateReader(req ReadParentRequest) observation.Reader {
	return observation.Reader{Jobs: req.Ledger, Decisions: req.Facts.Decisions, ApprovalWait: req.Facts.ApprovalWait, Readiness: req.Facts.Readiness}
}

func buildJobWorkerReading(
	ctx context.Context,
	req ReadParentRequest,
	projectID, parentID string,
	task api.WorkerTask,
	pendingDeliveryByJob map[string]api.WorkerTask,
	pendingOverlayByJob map[string]api.WorkerTask,
) (WorkerReading, error) {
	copied := task
	wr := WorkerReading{
		Key: WorkerRoundKey{
			ProjectID:            projectID,
			CoordinatorSessionID: parentID,
			WorkerID:             task.ID,
			Ordinal:              1,
			JobID:                task.ID,
		},
		ChildSessionID: task.ChildSessionID,
		AgentType:      task.AgentType,
		ScopeMode:      task.EffectiveScope().Mode,
		Isolated:       task.EffectiveScope().IsWrite() && strings.TrimSpace(task.WorkspaceRoot) != "",
		Role:           workerstate.RoleUnbound,
		JobStatus:      task.Status,
		OutcomeStatus:  outcomeStatusFromJob(task),

		job: &copied,
	}

	if _, ok := pendingDeliveryByJob[task.ID]; ok {
		wr.DeliveryOutstanding = true
		wr.PendingDeliveryJobs = []string{task.ID}
	}
	if _, ok := pendingOverlayByJob[task.ID]; ok {
		wr.Overlay = OverlayPending
		wr.PendingOverlayJobs = []string{task.ID}
	}

	snap, err := stateReader(req).Observe(ctx, workerrecords.Actor{}, workerrecords.Worker{}, workerrecords.StateSummary{HasOpenChanges: wr.Overlay == OverlayPending}, &copied)
	if err != nil {
		return WorkerReading{}, err
	}
	view, round := snap.View, snap.Facts.Latest
	wr.Reusable = view.Admits(workerstate.OpInstruct)
	wr.State = view.State
	wr.Reason = view.Reason
	wr.Ops = append([]workerstate.Operation(nil), view.Ops...)
	wr.DecisionPending = round.DecisionPending
	wr.ApprovalWait = round.ApprovalWait
	wr.Parked = round.Parked
	wr.Queued = round.Queued
	if round.Held {
		wr.Prerequisite = resolvePrerequisiteState(&copied)
	}
	return wr, nil
}

func resolveOverlayDisposition(
	facts workerstate.Facts,
	summary workerrecords.StateSummary,
	latestJob *api.WorkerTask,
	pendingOverlayByJob map[string]api.WorkerTask,
) OverlayDisposition {
	if facts.OpenChanges {
		return OverlayPending
	}
	if latestJob != nil {
		if _, ok := pendingOverlayByJob[latestJob.ID]; ok {
			return OverlayPending
		}
		switch latestJob.MergeStatus {
		case api.WorkerMergeStatusPending:
			if isPendingWriteOverlay(*latestJob) {
				return OverlayPending
			}
		case api.WorkerMergeStatusMerged:
			return OverlayLanded
		case api.WorkerMergeStatusRejected:
			return OverlayRejected
		case api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
		}
	}
	if facts.ShelvedChanges {
		return OverlayShelved
	}
	if summary.LatestChangedSettled != nil {
		switch summary.LatestChangedDisp.ChangeState {
		case workerrecords.ChangeLanded:
			return OverlayLanded
		case workerrecords.ChangeRejected:
			return OverlayRejected
		case workerrecords.ChangeShelved:
			return OverlayShelved
		}
	}
	return OverlayNone
}

func resolvePrerequisiteState(job *api.WorkerTask) PrerequisiteState {
	st := PrerequisiteState{Held: true}
	if job == nil || len(job.AfterWorkers) == 0 {
		st.ActionableFailure = true
		return st
	}
	for _, dep := range job.Dependencies {
		switch dep.State {
		case api.WorkerDependencyStateWaiting:
			st.HasActiveProducer = true
		case api.WorkerDependencyStateBlocked:
			st.ActionableFailure = true
		case api.WorkerDependencyStateUnreadable:
			st.Unreadable = true
		case api.WorkerDependencyStateReady:
		}
	}
	return st
}

func outcomeStatusFromJob(task api.WorkerTask) string {
	if !task.Status.IsTerminal() {
		return ""
	}
	if leg := strings.TrimSpace(api.WorkerTaskLegStatus(task)); leg != "" {
		return leg
	}
	return string(task.Status)
}
