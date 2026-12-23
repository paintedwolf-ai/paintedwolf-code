package coordinatorcontrol

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/turnadmission"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/watchkind"
)

type Workers struct {
	Runtime    *coordinator.Runtime
	Batch      *batchcontrol.Service
	Settlement *turnsettlement.Service
	Admission  *turnadmission.Service
	Digests    *workeroutcomes.Digests
	Results    *workeroutcomes.Results
	// Names names the worker a round notice is about.
	Names workercompletion.WorkerNames
	// RoundProvenance resolves a job's worker name, round ordinal, workflow
	// work ID, and latest sent message seq in one lookup when set.
	RoundProvenance func(ctx context.Context, jobID string) (worker string, ordinal int64, workID string, latestSent int64, ok bool, err error)
	OnWatchTerminal func(ctx context.Context, parentID, completingJobID string)
	OnWatchRunning  func(ctx context.Context, parentID, jobID, workerName string, kind watchkind.WorkerEvent, outcome, occID, summary string)
}

func (m *Workers) Terminal(ctx context.Context, parentID, completingJobID string) {
	if m == nil {
		return
	}
	m.Runtime.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, parentID, completingJobID)
	m.Batch.Reconcile(ctx, parentID)
	m.Batch.DisarmTerminal(ctx, parentID)
	m.Settlement.ReconcileSandbox(ctx, parentID)
	m.Admission.MaybePromote(ctx, parentID)
	m.Digests.Forget(completingJobID)
	if m.OnWatchTerminal != nil {
		m.OnWatchTerminal(ctx, parentID, completingJobID)
	}
}

// RoundNotice tells a worker's coordinator about its running round.
func (m *Workers) RoundNotice(ctx context.Context, parentID string, facts kick.WorkerRoundNoticeFacts) {
	parentID = strings.TrimSpace(parentID)
	if m == nil || parentID == "" || strings.TrimSpace(facts.JobID) == "" {
		return
	}
	facts = m.addressed(ctx, facts)
	if m.OnWatchRunning != nil {
		occ := "worker_notice:" + facts.JobID
		m.OnWatchRunning(ctx, parentID, facts.JobID, facts.Worker, watchkind.WorkerEventNotice, "notice", occ, "")
	}
	m.Runtime.CoordinatorLoop().Nudges.NudgeWorkerRoundNotice(ctx, parentID, facts.JobID, anchor.Envelope{WorkerRoundNotice: &facts})
}

// addressed adds what the coordinator knows the round's worker by: its name,
// round ordinal, workflow work ID, and latest message.
func (m *Workers) addressed(ctx context.Context, facts kick.WorkerRoundNoticeFacts) kick.WorkerRoundNoticeFacts {
	if m.RoundProvenance == nil {
		return facts
	}
	if worker, ord, workID, latest, ok, err := m.RoundProvenance(ctx, facts.JobID); err == nil && ok {
		facts.Worker = worker
		facts.RoundOrdinal = ord
		if facts.WorkflowWorkID == "" {
			facts.WorkflowWorkID = workID
		}
		facts.LatestMessageSeq = latest
	}
	return facts
}

// PrerequisiteBlocked tells a coordinator that a waiting worker's
// prerequisite can no longer be met, naming both workers and why.
func (m *Workers) PrerequisiteBlocked(ctx context.Context, parentID, consumerJobID, producerJobID, reason string) {
	parentID = strings.TrimSpace(parentID)
	if m == nil || parentID == "" || strings.TrimSpace(consumerJobID) == "" {
		return
	}
	workerName := m.Names.Name(ctx, consumerJobID)
	if m.OnWatchRunning != nil {
		occ := "worker_prereq_blocked:" + consumerJobID + ":" + producerJobID + ":" + reason
		m.OnWatchRunning(ctx, parentID, consumerJobID, workerName, watchkind.WorkerEventNotice, "notice", occ, reason)
	}
	env := anchor.Envelope{Vars: map[string]any{
		"worker": workerName, "producer": m.Names.Name(ctx, producerJobID), "producer_state": reason,
	}}
	m.Runtime.CoordinatorLoop().Nudges.NudgeWorkerPrerequisiteBlocked(ctx, parentID, consumerJobID, env)
}

// MessageNeedsReply wakes a coordinator for a running worker's message that
// asks for an answer.
func (m *Workers) MessageNeedsReply(ctx context.Context, parentID, jobID string) {
	parentID = strings.TrimSpace(parentID)
	if m == nil || parentID == "" || strings.TrimSpace(jobID) == "" {
		return
	}
	if m.OnWatchRunning != nil {
		workerName := m.Names.Name(ctx, jobID)
		occ := "worker_message:" + strings.TrimSpace(jobID)
		m.OnWatchRunning(ctx, parentID, strings.TrimSpace(jobID), workerName, watchkind.WorkerEventMessage, "message", occ, "")
	}
	m.Runtime.CoordinatorLoop().Nudges.NudgeWorkerMessage(ctx, parentID, strings.TrimSpace(jobID))
}

func (m *Workers) AfterTerminal(
	ctx context.Context,
	parentID, completingJobID string,
	env anchor.Envelope,
) {
	if m == nil || strings.TrimSpace(parentID) == "" || strings.TrimSpace(completingJobID) == "" {
		return
	}
	_ = m.Runtime.CoordinatorLoop().Nudges.NudgeAfterWorkerJobTerminal(
		ctx,
		parentID,
		completingJobID,
		anchor.WorkerTaskFinished,
		anchor.WorkerTaskFinished,
		"",
		env,
	)
}
