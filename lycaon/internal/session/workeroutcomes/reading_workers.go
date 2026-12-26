package workeroutcomes

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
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
	f := workerstate.Facts{
		Closed:         w.ClosedAt != "",
		Planned:        w.LegID != "" && !summary.HasRounds,
		Role:           workerstate.RoleUnbound,
		OpenChanges:    summary.HasOpenChanges,
		ShelvedChanges: summary.HasShelvedChanges,
	}
	if w.LegID != "" || w.WorkflowWorkID != "" {
		f.Role = workerstate.RolePlanned
	}
	if summary.HasReviewerRound {
		f.Role = workerstate.RoleReviewer
	}
	unaccounted, err := reportHoldingJobs(ctx, req, summary)
	if err != nil {
		return WorkerReading{}, err
	}
	for _, jobID := range unaccounted {
		job, err := readJob(ctx, req, jobID)
		if err != nil {
			return WorkerReading{}, err
		}
		if job != nil && api.WorkerTaskLegStatus(*job) == workercompletion.LegStatusComplete {
			f.UnaccountedComplete = true
			break
		}
	}
	if !f.Closed && w.ChildSessionID == "" && summary.HasSettledRound {
		f.SessionUnusable = true
	}

	var latestJob *api.WorkerTask
	if summary.LatestRound != nil {
		job, err := readJob(ctx, req, summary.LatestRound.JobID)
		if err != nil {
			return WorkerReading{}, err
		}
		if job != nil {
			copied := *job
			latestJob = &copied
		}
		roundFacts, err := deriveRoundFacts(ctx, req, w.ChildSessionID, *summary.LatestRound, latestJob)
		if err != nil {
			return WorkerReading{}, err
		}
		f.Latest = roundFacts
	}
	if req.Facts.Readiness != nil && !f.Closed {
		recovery, err := req.Facts.Readiness(ctx, actor, w.ID)
		if err != nil {
			return WorkerReading{}, err
		}
		f.Recovery = recovery
	}
	view := workerstate.Derive(f)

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
		Reusable:         !f.Closed && !f.SessionUnusable,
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
			prereq, err := resolvePrerequisiteState(ctx, req, latestJob)
			if err != nil {
				return WorkerReading{}, err
			}
			wr.Prerequisite = prereq
		}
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
		if wr.OutcomeStatus == "" {
			job, err := readJob(ctx, req, summary.LatestResult.JobID)
			if err != nil {
				return WorkerReading{}, err
			}
			if job != nil {
				wr.OutcomeStatus = outcomeStatusFromJob(*job)
			}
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
			task, err := readJob(ctx, req, id)
			if err != nil {
				return nil, err
			}
			if task != nil && TaskResultStanding(task).CarriesOn() {
				continue
			}
		}
		out = append(out, id)
	}
	return out, nil
}

func deriveRoundFacts(
	ctx context.Context,
	req ReadParentRequest,
	childSessionID string,
	latest workerrecords.Round,
	job *api.WorkerTask,
) (*workerstate.Round, error) {
	out := &workerstate.Round{Settled: latest.SettledAt != ""}
	if out.Settled {
		if job != nil {
			out.Reported = workercompletion.IsLegStatus(api.WorkerTaskLegStatus(*job))
		}
		return out, nil
	}
	if childSessionID != "" && req.Facts.Decisions != nil {
		dec, ok, err := req.Facts.Decisions.Get(ctx, childSessionID)
		if err != nil {
			return nil, err
		}
		out.DecisionPending = ok && dec.WorkerID == latest.JobID
	}
	if job != nil {
		if err := applyRoundJobStatus(ctx, req, job, out); err != nil {
			return nil, err
		}
	}
	if childSessionID != "" && req.Facts.ApprovalWait != nil {
		out.ApprovalWait = req.Facts.ApprovalWait(ctx, childSessionID)
	}
	return out, nil
}

func applyRoundJobStatus(ctx context.Context, req ReadParentRequest, task *api.WorkerTask, round *workerstate.Round) error {
	switch task.Status {
	case api.WorkerStatusHeld:
		round.Held = !round.DecisionPending
	case api.WorkerStatusPending:
		waiting, err := jobPrerequisitePending(ctx, req, *task)
		if err != nil {
			return err
		}
		round.Held, round.Queued = waiting, !waiting
	case api.WorkerStatusWaiting:
		round.Parked = true
	case api.WorkerStatusRunning, api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
	}
	return nil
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
		Reusable:       true,
		job:            &copied,
	}

	if _, ok := pendingDeliveryByJob[task.ID]; ok {
		wr.DeliveryOutstanding = true
		wr.PendingDeliveryJobs = []string{task.ID}
	}
	if _, ok := pendingOverlayByJob[task.ID]; ok {
		wr.Overlay = OverlayPending
		wr.PendingOverlayJobs = []string{task.ID}
	}

	round := &workerstate.Round{Settled: task.Status.IsTerminal()}
	if round.Settled {
		round.Reported = workercompletion.IsLegStatus(api.WorkerTaskLegStatus(task))
	} else {
		if task.ChildSessionID != "" && req.Facts.Decisions != nil {
			dec, ok, err := req.Facts.Decisions.Get(ctx, task.ChildSessionID)
			if err != nil {
				return WorkerReading{}, err
			}
			round.DecisionPending = ok && dec.WorkerID == task.ID
		}
		if task.ChildSessionID != "" && req.Facts.ApprovalWait != nil {
			round.ApprovalWait = req.Facts.ApprovalWait(ctx, task.ChildSessionID)
		}
		if err := applyRoundJobStatus(ctx, req, &task, round); err != nil {
			return WorkerReading{}, err
		}
	}

	facts := workerstate.Facts{
		Role:        workerstate.RoleUnbound,
		Latest:      round,
		OpenChanges: wr.Overlay == OverlayPending,
	}
	view := workerstate.Derive(facts)
	wr.State = view.State
	wr.Reason = view.Reason
	wr.Ops = append([]workerstate.Operation(nil), view.Ops...)
	wr.DecisionPending = round.DecisionPending
	wr.ApprovalWait = round.ApprovalWait
	wr.Parked = round.Parked
	wr.Queued = round.Queued
	if round.Held {
		prereq, err := resolvePrerequisiteState(ctx, req, &copied)
		if err != nil {
			return WorkerReading{}, err
		}
		wr.Prerequisite = prereq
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
		var dispState string
		var hasCheckpoint bool
		if summary.LatestResult != nil && summary.LatestResult.JobID == latestJob.ID {
			dispState = summary.LatestResultDisp.ChangeState
			hasCheckpoint = summary.LatestResult.CheckpointID != ""
		} else if summary.LatestChangedSettled != nil && summary.LatestChangedSettled.JobID == latestJob.ID {
			dispState = summary.LatestChangedDisp.ChangeState
			hasCheckpoint = summary.LatestChangedSettled.CheckpointID != ""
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

// readJob returns nil when there is no such job.
func readJob(ctx context.Context, req ReadParentRequest, jobID string) (*api.WorkerTask, error) {
	if req.Ledger == nil || jobID == "" {
		return nil, nil
	}
	job, found, err := req.Ledger.ReadTask(ctx, jobID)
	if err != nil || !found {
		return nil, err
	}
	return job, nil
}

func jobPrerequisitePending(ctx context.Context, req ReadParentRequest, job api.WorkerTask) (bool, error) {
	for _, afterID := range job.AfterWorkers {
		_, facts, err := producerAssignment(ctx, req, afterID)
		if err != nil {
			return false, err
		}
		if !api.WorkerAssignmentReady(facts) {
			return true, nil
		}
	}
	return false, nil
}

// producerAssignment reads the producer a prerequisite names: its latest round
// job and the facts that decide whether its assignment is ready.
func producerAssignment(ctx context.Context, req ReadParentRequest, jobID string) (string, api.WorkerAssignmentFacts, error) {
	state := workerrecords.ProducerState{LatestJobID: jobID}
	if req.Facts.Records != nil {
		read, err := req.Facts.Records.ProducerStateForJob(ctx, jobID)
		if err != nil {
			return "", api.WorkerAssignmentFacts{}, err
		}
		state = read
	}
	latest, err := readJob(ctx, req, state.LatestJobID)
	if err != nil {
		return "", api.WorkerAssignmentFacts{}, err
	}
	return state.LatestJobID, state.Facts(latest), nil
}

func resolvePrerequisiteState(ctx context.Context, req ReadParentRequest, job *api.WorkerTask) (PrerequisiteState, error) {
	st := PrerequisiteState{Held: true}
	if job == nil || len(job.AfterWorkers) == 0 {
		// Held without any active producer cannot make forward progress on its own.
		st.ActionableFailure = true
		return st, nil
	}
	for _, afterID := range job.AfterWorkers {
		latestID, facts, err := producerAssignment(ctx, req, afterID)
		if err != nil {
			return PrerequisiteState{}, err
		}
		upstream := facts.LatestJob
		ready := api.WorkerAssignmentReady(facts)
		active := facts.LatestRoundUnsettled || upstream != nil && isJobActiveProducer(upstream.Status)
		blocked := !ready && !active
		pd := ProducerDisposition{
			JobID:   latestID,
			Ready:   ready,
			Active:  active,
			Blocked: blocked,
		}
		if upstream != nil {
			pd.JobStatus = upstream.Status
		}
		if req.Facts.Records != nil && latestID != "" {
			names, ok, err := req.Facts.Records.NamesByJob(ctx, latestID)
			if err != nil {
				return PrerequisiteState{}, err
			}
			if ok {
				pd.WorkerName = names.Worker
			}
		}
		if active {
			st.HasActiveProducer = true
		}
		if blocked {
			st.ActionableFailure = true
		}
		st.Producers = append(st.Producers, pd)
	}
	return st, nil
}

func isJobActiveProducer(status api.WorkerStatus) bool {
	return status.IsUnsettled()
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
