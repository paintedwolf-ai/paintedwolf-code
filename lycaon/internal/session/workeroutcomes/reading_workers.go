package workeroutcomes

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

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
	f, latestJob := snap.Facts, snap.LatestJob
	wr := WorkerReading{
		Key: WorkerRoundKey{
			ProjectID:            projectID,
			CoordinatorSessionID: parentID,
			WorkerID:             w.ID,
			WorkerName:           w.Name,
		},
		ChildSessionID: w.ChildSessionID,
		AgentType:      w.AgentType,
		ScopeMode:      api.TaskScopeMode(w.ScopeMode),
	}
	wr.applyState(snap)

	if summary.LatestRound != nil {
		wr.Key.Ordinal = summary.LatestRound.Ordinal
		wr.Key.JobID = summary.LatestRound.JobID
		if summary.LatestRound.ResultID != "" {
			wr.ResultID = summary.LatestRound.ResultID
		}
		var disp workerrecords.Disposition
		if summary.LatestResult != nil && summary.LatestResult.JobID == summary.LatestRound.JobID {
			disp = summary.LatestResultDisp
		}
		wr.Need = NeedOf(f.Closed, *summary.LatestRound, latestJob, disp)
	}

	unaccounted, err := reportHoldingJobs(ctx, req, summary)
	if err != nil {
		return WorkerReading{}, err
	}
	wr.UnaccountedJobs = unaccounted
	if summary.LatestResult != nil {
		if wr.ResultID == "" {
			wr.ResultID = summary.LatestResult.ResultID
		}
		wr.LatestResultJobID = strings.TrimSpace(summary.LatestResult.JobID)
		wr.LatestResultOrdinal = summary.LatestResult.Ordinal
		latestAccounted := summary.LatestResultDisp.AccountedAt != ""
		wr.Accounted = latestAccounted && len(wr.UnaccountedJobs) == 0
		if wr.OutcomeStatus == "" && snap.LatestResultJob != nil {
			wr.OutcomeStatus = outcomeStatusFromJob(*snap.LatestResultJob)
		}
	}
	sort.Strings(wr.UnaccountedJobs)
	wr.Unaccounted = len(wr.UnaccountedJobs) > 0

	wr.Overlay = resolveOverlayDisposition(f, summary, latestJob, pendingOverlayByJob)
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
	if summary.LatestChangedSettled != nil && summary.LatestChangedSettled.JobID != "" && summary.LatestChangedSettled.JobID != wr.Key.JobID {
		if _, pending := pendingOverlayByJob[summary.LatestChangedSettled.JobID]; pending {
			wr.PendingOverlayJobs = append(wr.PendingOverlayJobs, summary.LatestChangedSettled.JobID)
			wr.Overlay = OverlayPending
		}
	}
	sort.Strings(wr.PendingDeliveryJobs)
	sort.Strings(wr.PendingOverlayJobs)
	return wr, nil
}

// readJob returns a job of the ledger, or nil when there is none by that ID.
func readJob(ctx context.Context, req ReadParentRequest, jobID string) (*api.WorkerTask, error) {
	if jobID == "" {
		return nil, nil
	}
	job, _, err := parentJobs{req.Ledger}.ReadTask(ctx, jobID)
	return job, err
}

// parentJobs refuses a job with an unreadable stored assignment or result: a
// parent's wait may not count it as answered.
type parentJobs struct{ CycleLedger }

func (l parentJobs) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	job, found, err := l.CycleLedger.ReadTask(ctx, jobID)
	if err == nil && job != nil && job.WorkspaceKind == api.WorkerWorkspaceKindUnreadable {
		return nil, false, fmt.Errorf("%w: job %s has an unreadable stored assignment or result", ErrResultStandingUnknown, jobID)
	}
	return job, found, err
}

// reportHoldingJobs lists a worker's unaccounted results that a final report
// must wait for. A part is left out once its worker carried on, because the
// next round answers for it; if that round ended without a result of its own,
// the part still holds.
func reportHoldingJobs(ctx context.Context, req ReadParentRequest, summary workerrecords.StateSummary) ([]string, error) {
	ids := summary.UnaccountedJobs
	latestID := ""
	if r := summary.LatestResult; r != nil && r.SettledAt != "" && summary.LatestResultDisp.AccountedAt == "" {
		latestID = strings.TrimSpace(r.JobID)
		ids = append(slices.Clone(ids), latestID)
	}
	unanswered := summary.LatestRound != nil && summary.LatestResult != nil &&
		summary.LatestRound.SettledAt != "" && summary.LatestRound.Ordinal > summary.LatestResult.Ordinal
	var out []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || slices.Contains(out, id) {
			continue
		}
		if !(unanswered && id == latestID) {
			job, err := readJob(ctx, req, id)
			if err != nil {
				return nil, err
			}
			if job != nil && TaskResultStanding(job).CarriesOn() {
				continue
			}
		}
		out = append(out, id)
	}
	return out, nil
}

func stateReader(req ReadParentRequest) StateReader {
	return StateReader{Jobs: parentJobs{req.Ledger}, Decisions: req.Facts.Decisions, ApprovalWait: req.Facts.ApprovalWait, Readiness: req.Facts.Readiness}
}

func buildJobWorkerReading(
	ctx context.Context,
	req ReadParentRequest,
	projectID, parentID string,
	task api.WorkerTask,
	pendingDeliveryByJob map[string]api.WorkerTask,
	pendingOverlayByJob map[string]api.WorkerTask,
) (WorkerReading, error) {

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
	}
	// A job outside the worker records has no worker to instruct, so it states
	// its standing and needs nothing.
	if task.Status.IsTerminal() {
		wr.Need.Standing = TaskResultStanding(&task)
	}

	if _, ok := pendingDeliveryByJob[task.ID]; ok {
		wr.DeliveryOutstanding = true
		wr.PendingDeliveryJobs = []string{task.ID}
	}
	if _, ok := pendingOverlayByJob[task.ID]; ok {
		wr.Overlay = OverlayPending
		wr.PendingOverlayJobs = []string{task.ID}
	}

	snap, err := stateReader(req).Observe(ctx, workerrecords.Actor{}, workerrecords.Worker{}, workerrecords.StateSummary{HasOpenChanges: wr.Overlay == OverlayPending}, &task)
	if err != nil {
		return WorkerReading{}, err
	}
	wr.applyState(snap)
	return wr, nil
}

func (wr *WorkerReading) applyState(s Observation) {
	wr.Role = s.Facts.Role
	wr.State, wr.Reason, wr.Ops = s.View.State, s.View.Reason, s.View.Ops
	wr.Closed = wr.State == api.WorkerStateClosed
	wr.RecoveryRequired = s.Facts.Recovery != workerstate.NoRecovery
	wr.OpenDecision = s.OpenDecision
	wr.Planned = s.Facts.Planned
	wr.Reusable = s.View.Admits(workerstate.OpInstruct)
	if job := s.LatestJob; job != nil {
		wr.job = job
		wr.JobStatus = job.Status
		wr.ScopeMode = job.EffectiveScope().Mode
		wr.Isolated = job.EffectiveScope().IsWrite() && strings.TrimSpace(job.WorkspaceRoot) != ""
		wr.OutcomeStatus = outcomeStatusFromJob(*job)
	}
	if round := s.Facts.Latest; round != nil {
		wr.DecisionPending = round.DecisionPending
		wr.ApprovalWait = round.ApprovalWait
		wr.Parked = round.Parked
		wr.Queued = round.Queued
		wr.RoundOpen = !round.Settled
		if round.Held {
			wr.Prerequisite = resolvePrerequisiteState(s.LatestJob)
		}
	}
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
		var dispState string
		var hasCheckpoint bool
		if summary.LatestResult != nil && summary.LatestResult.JobID == latestJob.ID {
			dispState = summary.LatestResultDisp.ChangeState
			hasCheckpoint = summary.LatestResult.SealedCheckpoint() != ""
		} else if summary.LatestChangedSettled != nil && summary.LatestChangedSettled.JobID == latestJob.ID {
			dispState = summary.LatestChangedDisp.ChangeState
			hasCheckpoint = summary.LatestChangedSettled.SealedCheckpoint() != ""
		}
		switch workerstate.RoundChange(workerstate.RoundChangeFacts{
			HasCheckpoint: hasCheckpoint,
			ChangeState:   dispState,
			WriteScope:    latestJob.EffectiveScope().IsWrite(),
			MergeStatus:   latestJob.MergeStatus,
		}) {
		case workerstate.ResultChangeOpen:
			if latestJob.HasLandableOverlay() {
				return OverlayPending
			}
		case workerstate.ResultChangeLanded:
			return OverlayLanded
		case workerstate.ResultChangeRejected:
			return OverlayRejected
		case workerstate.ResultChangeShelved:
			return OverlayShelved
		case workerstate.ResultChangeNone:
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
