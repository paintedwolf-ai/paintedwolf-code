package workeroutcomes

import (
	"context"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// StateReader supplies the live state that supplements a durable round summary.
type StateReader struct {
	Jobs interface {
		ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
	}
	Decisions interface {
		Get(context.Context, string) (api.WorkerDecisionRequest, bool, error)
	}
	Readiness    func(context.Context, workerrecords.Actor, string) (workerstate.RecoveryCause, error)
	ApprovalWait func(context.Context, string) (bool, error)
}

// Observation keeps the job and derived view together so callers need not read again.
type Observation struct {
	OpenDecision    *api.WorkerDecisionRequest
	LatestJob       *api.WorkerTask
	LatestResultJob *api.WorkerTask
	Facts           workerstate.Facts
	View            workerstate.View
}

// Observe derives the worker's state from the same bounded summary for the
// roster, operations and parent waits. A job without a worker record supplies
// the round directly, with its terminal status defining settlement.
func (r StateReader) Observe(ctx context.Context, actor workerrecords.Actor, w workerrecords.Worker, summary workerrecords.StateSummary, standalone *api.WorkerTask) (Observation, error) {
	var err error
	var snap Observation
	if standalone != nil {
		summary.LatestRound = &workerrecords.Round{JobID: standalone.ID}
		summary.HasRounds = true
		w.ChildSessionID = standalone.ChildSessionID
		snap.LatestJob = standalone
	} else if summary.LatestRound != nil {
		snap.LatestJob, err = r.readJob(ctx, summary.LatestRound.JobID)
		if err != nil {
			return Observation{}, err
		}
	}
	if summary.LatestResult != nil {
		if summary.LatestRound != nil && summary.LatestResult.JobID == summary.LatestRound.JobID {
			snap.LatestResultJob = snap.LatestJob
		} else {
			snap.LatestResultJob, err = r.readJob(ctx, summary.LatestResult.JobID)
			if err != nil {
				return Observation{}, err
			}
		}
	}
	f := workerstate.Facts{
		InstructionsUnreadable: w.Damage != nil,
		Closed:                 w.ClosedAt != "",
		Planned:                w.LegID != "" && !summary.HasRounds,
		Role:                   workerstate.RoleUnbound,
		OpenChanges:            summary.HasOpenChanges,
		ShelvedChanges:         summary.HasShelvedChanges,
	}
	if w.LegID != "" || w.WorkflowWorkID != "" {
		f.Role = workerstate.RolePlanned
	}
	if summary.HasReviewerRound {
		f.Role = workerstate.RoleReviewer
	}
	for _, jobID := range summary.UnaccountedJobs {
		job := snap.LatestResultJob
		if summary.LatestResult == nil || summary.LatestResult.JobID != jobID {
			job, err = r.readJob(ctx, jobID)
			if err != nil {
				return Observation{}, err
			}
		}
		if job == nil {
			continue
		}
		if api.WorkerTaskLegStatus(*job) == string(api.CompletionLegStatusComplete) && !TaskResultStanding(job).CarriesOn() {
			f.UnaccountedComplete = true
			break
		}
	}
	// A settled round without a chat leaves nothing to instruct.
	lostChat := standalone == nil && w.ChildSessionID == "" && summary.LatestRound != nil && summary.LatestRound.SettledAt != ""
	f.SessionUnusable = w.ClosedReason == workerrecords.CloseChatDeleted || lostChat
	if summary.LatestRound != nil {
		latest := *summary.LatestRound

		settled := latest.SettledAt != "" || standalone != nil && standalone.Status.IsTerminal()
		f.Latest, err = r.round(ctx, w.ChildSessionID, latest.JobID, snap.LatestJob, settled, &snap.OpenDecision)
		if err != nil {
			return Observation{}, err
		}
	}
	if f.Latest != nil && f.Latest.Settled && summary.LatestRound.ResultID != "" {
		f.Latest.Unaccounted = summary.LatestResultDisp.AccountedAt == ""
	}
	if standalone == nil && r.Readiness != nil && !f.Closed && !f.SessionUnusable {
		if f.Recovery, err = r.Readiness(ctx, actor, w.ID); err != nil {
			return Observation{}, err
		}
	}
	snap.Facts = f
	snap.View = workerstate.Derive(f)
	return snap, nil
}

func (r StateReader) readJob(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	if r.Jobs == nil {
		return nil, nil
	}
	job, found, err := r.Jobs.ReadTask(ctx, jobID)
	if err != nil || !found {
		return nil, err
	}
	return job, nil
}

func (r StateReader) round(ctx context.Context, child, jobID string, job *api.WorkerTask, settled bool, decision **api.WorkerDecisionRequest) (*workerstate.Round, error) {
	out := &workerstate.Round{Settled: settled}
	if settled {
		out.Reported = job != nil && slices.Contains(api.AllCompletionLegStatusValues(), api.CompletionLegStatus(api.WorkerTaskLegStatus(*job)))
		return out, nil
	}
	if child != "" && r.Decisions != nil {
		dec, ok, err := r.Decisions.Get(ctx, child)
		if err != nil {
			return nil, err
		}
		out.DecisionPending = ok && dec.WorkerID == jobID
		if out.DecisionPending {
			*decision = &dec
		}
	}
	if job != nil {
		switch job.Status {
		case api.WorkerStatusHeld:
			// A job suspended on its decision is held too; it waits on the
			// coordinator's answer, not on a prerequisite.
			out.Hold(workerstate.HoldReason(job.HoldReason))
		case api.WorkerStatusPending:
			// A job waits on its prerequisites before it queues for a slot.
			out.Queued = api.PrerequisitesReady(job)
			out.Held = !out.Queued
		case api.WorkerStatusWaiting:
			out.Parked = true
		case api.WorkerStatusRunning, api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		default:
			return nil, fmt.Errorf("workerops: unknown worker status %q", job.Status)
		}
	}
	if child != "" && r.ApprovalWait != nil {
		waiting, err := r.ApprovalWait(ctx, child)
		if err != nil {
			return nil, err
		}
		out.ApprovalWait = waiting
	}
	return out, nil
}
