package coordinatorcontrol

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/watchkind"
)

type Workers struct {
	Runtime    *coordinator.Runtime
	Batch      *batchcontrol.Service
	Settlement *turnsettlement.Service
	Digests    *workeroutcomes.Digests
	Results    *workeroutcomes.Results
	// Names names the worker a round notice is about.
	Names workercompletion.WorkerNames
	// RoundProvenance resolves a job's worker name, round ordinal, workflow
	// work ID, and latest sent message seq in one lookup when set.
	RoundProvenance func(ctx context.Context, jobID string) (worker string, ordinal int64, workID string, latestSent int64, ok bool, err error)
	EventsDB        interface {
		BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error)
	}
	OnWatchTerminal func(ctx context.Context, parentID, completingJobID string)
	OnWatchRunning  func(ctx context.Context, parentID, jobID string, kind watchkind.WorkerEvent, outcome, occID, summary string)
}

func (m *Workers) Terminal(ctx context.Context, parentID, completingJobID string) {
	if m == nil {
		return
	}
	m.Runtime.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, parentID, completingJobID)
	m.Batch.Reconcile(ctx, parentID)
	m.Batch.DisarmTerminal(ctx, parentID)
	m.Settlement.ReconcileSandbox(ctx, parentID)
	m.Digests.Forget(completingJobID)
	if m.OnWatchTerminal != nil {
		m.OnWatchTerminal(ctx, parentID, completingJobID)
	}
}

// RoundNotice records a notice about a worker's running round and tells its
// coordinator. The event is the notice's only record, so one that cannot be
// written is not told either, and the caller raises it again. One that is
// recorded already is not told again, also when the host stopped before it
// told it.
func (m *Workers) RoundNotice(ctx context.Context, parentID string, facts kick.WorkerRoundNoticeFacts) error {
	parentID = strings.TrimSpace(parentID)
	if m == nil || parentID == "" || strings.TrimSpace(facts.JobID) == "" {
		return nil
	}
	facts, err := m.addressed(ctx, facts)
	if err != nil {
		return err
	}
	occ := noticeSource(facts)
	fresh, err := m.recordEvent(ctx, questionledgers.EventInput{
		Kind:           "notice",
		TaskID:         strings.TrimSpace(facts.JobID),
		Round:          facts.RoundOrdinal,
		SourceRecordID: occ,
	})
	if err != nil || !fresh {
		return err
	}
	if m.OnWatchRunning != nil {
		m.OnWatchRunning(ctx, parentID, facts.JobID, watchkind.WorkerEventNotice, "notice", occ, "")
	}
	m.Runtime.CoordinatorLoop().Nudges.NudgeWorkerRoundNotice(ctx, parentID, facts.JobID, anchor.Envelope{WorkerRoundNotice: &facts})
	return nil
}

// noticeSource identifies a notice by what made it due, so that each threshold
// of a round, and of each silence in it, is one notice.
func noticeSource(facts kick.WorkerRoundNoticeFacts) string {
	due := strconv.FormatInt(facts.Threshold, 10)
	if facts.Kind == kick.RoundNoticeQuiet {
		due = fmt.Sprintf("%d:%s", facts.QuietSince.UnixNano(), due)
	}
	return fmt.Sprintf("notice:%s:%s:%s", strings.TrimSpace(facts.JobID), strings.TrimSpace(facts.Kind), due)
}

// recordEvent stores event and reports whether it was not recorded before.
func (m *Workers) recordEvent(ctx context.Context, event questionledgers.EventInput) (bool, error) {
	if m.EventsDB == nil {
		return true, nil
	}
	tx, err := m.EventsDB.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin %s event: %w", event.Kind, err)
	}
	defer func() { _ = tx.Rollback() }()
	event.CreatedAt = time.Now().UTC()
	fresh, err := questionledgers.AppendNewEventTx(ctx, tx, event)
	if err != nil {
		return false, fmt.Errorf("record %s event: %w", event.Kind, err)
	}
	return fresh, tx.Commit()
}

// addressed adds what the coordinator knows the round's worker by: its name,
// round ordinal, workflow work ID, and latest message. A round that no worker
// record names stays as it is.
func (m *Workers) addressed(ctx context.Context, facts kick.WorkerRoundNoticeFacts) (kick.WorkerRoundNoticeFacts, error) {
	if m.RoundProvenance == nil {
		return facts, nil
	}
	worker, ord, workID, latest, ok, err := m.RoundProvenance(ctx, facts.JobID)
	if err != nil {
		return facts, fmt.Errorf("read the round of %s: %w", facts.JobID, err)
	}
	if ok {
		facts.Worker, facts.RoundOrdinal, facts.LatestMessageSeq = worker, ord, latest
		if facts.WorkflowWorkID == "" {
			facts.WorkflowWorkID = workID
		}
	}
	return facts, nil
}

// PrerequisiteBlocked tells a coordinator that a waiting worker's
// prerequisite can no longer be met, naming both workers and why. Like a round
// notice, it is told only once it is recorded and not again after that.
// blockingJobID is the producer's round that blocks, so a later round that
// blocks for the same reason is told as well.
func (m *Workers) PrerequisiteBlocked(ctx context.Context, parentID, consumerJobID, producerJobID, blockingJobID, reason string) error {
	parentID = strings.TrimSpace(parentID)
	if m == nil || parentID == "" || strings.TrimSpace(consumerJobID) == "" {
		return nil
	}
	fresh, err := m.recordWorkerBlockedEvent(ctx, consumerJobID, producerJobID, blockingJobID, reason)
	if err != nil || !fresh {
		return err
	}
	if m.OnWatchRunning != nil {
		occ := "worker_prereq_blocked:" + consumerJobID + ":" + producerJobID + ":" + blockingJobID + ":" + reason
		m.OnWatchRunning(ctx, parentID, consumerJobID, watchkind.WorkerEventNotice, "notice", occ, reason)
	}
	env := anchor.Envelope{Vars: map[string]any{
		"worker": m.Names.Name(ctx, consumerJobID), "producer": m.Names.Name(ctx, producerJobID), "producer_state": reason,
	}}
	m.Runtime.CoordinatorLoop().Nudges.NudgeWorkerPrerequisiteBlocked(ctx, parentID, consumerJobID, env)
	return nil
}

// recordWorkerBlockedEvent reports whether the block was not recorded before.
func (m *Workers) recordWorkerBlockedEvent(ctx context.Context, consumerJobID, producerJobID, blockingJobID, reason string) (bool, error) {
	consumer, producer := strings.TrimSpace(consumerJobID), strings.TrimSpace(producerJobID)
	if producer == "" {
		return true, nil
	}
	return m.recordEvent(ctx, questionledgers.EventInput{
		Kind:           "worker_blocked",
		TaskID:         consumer,
		SourceRecordID: "prereq:" + consumer + ":" + producer + ":" + strings.TrimSpace(blockingJobID) + ":" + strings.TrimSpace(reason),
	})
}

// MessageNeedsReply wakes a coordinator for a running worker's message that
// asks for an answer.
func (m *Workers) MessageNeedsReply(ctx context.Context, parentID, jobID string) {
	parentID = strings.TrimSpace(parentID)
	if m == nil || parentID == "" || strings.TrimSpace(jobID) == "" {
		return
	}
	if m.OnWatchRunning != nil {
		occ := "worker_message:" + strings.TrimSpace(jobID)
		m.OnWatchRunning(ctx, parentID, strings.TrimSpace(jobID), watchkind.WorkerEventMessage, "message", occ, "")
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
