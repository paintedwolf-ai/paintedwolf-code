package worker

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/pkg/api"
)

// QuietRounds tells a coordinator when one of its working rounds has made no
// durable progress for a while. It informs; it never stops or slows a round.
type QuietRounds struct {
	// Jobs lists pending and running worker jobs.
	Jobs func(ctx context.Context) ([]api.WorkerTask, error)
	// Progress is the time of a child session's latest durable turn progress.
	Progress func(ctx context.Context, childSessionID string) (time.Time, error)
	// AwaitingApproval reports a child session held at a person's approval.
	AwaitingApproval func(ctx context.Context, childSessionID string) bool
	// Waiting reports a pending job held on a prerequisite, which is not quiet.
	Waiting func(ctx context.Context, task *api.WorkerTask) bool
	// PauseEnded is when a workflow run last resumed from a pause; zero when
	// it never paused.
	PauseEnded func(ctx context.Context, runID string) time.Time
	// Notify records and delivers a round notice to the worker's coordinator.
	// One that fails is raised again at the next check.
	Notify func(ctx context.Context, parentID string, facts kick.WorkerRoundNoticeFacts) error
	After  time.Duration
	Now    func() time.Time

	started    time.Time
	lastPass   time.Time
	openWindow map[string]time.Time
}

// Check raises a notice for each working round whose quiet time crossed the
// threshold or one of its doublings since the previous check.
func (q *QuietRounds) Check(ctx context.Context) {
	if q == nil || q.Jobs == nil || q.Notify == nil {
		return
	}
	now := q.now()
	if q.started.IsZero() {
		q.started, q.lastPass = now, now
		return
	}
	prev := q.lastPass
	after := q.After
	if after <= 0 {
		after = spawn.DefaultRoundPolicy().QuietNoticeAfter
	}
	jobs, err := q.Jobs(ctx)
	if err != nil {
		// The window stays open, so the next pass still sees its crossings.
		workerPollerLog.Warn("list worker rounds for quiet notices", "error", err)
		return
	}
	q.lastPass = now
	active := make(map[string]struct{}, len(jobs))
	for i := range jobs {
		task := &jobs[i]
		active[task.ID] = struct{}{}
		if !q.working(ctx, task) {
			delete(q.openWindow, task.ID)
			continue
		}
		since, err := q.quietSince(ctx, task)
		if err != nil {
			workerPollerLog.Warn("read worker progress for quiet notice", "job_id", task.ID, "error", err)
			if q.openWindow == nil {
				q.openWindow = make(map[string]time.Time)
			}
			if _, exists := q.openWindow[task.ID]; !exists {
				q.openWindow[task.ID] = prev
			}
			continue
		}
		jobPrev := prev
		if earlier, ok := q.openWindow[task.ID]; ok {
			jobPrev = earlier
			delete(q.openWindow, task.ID)
		}
		if spawn.ThresholdCrossed(int64(jobPrev.Sub(since)), int64(now.Sub(since)), int64(after)) {
			if err := q.Notify(ctx, task.ParentSessionID, quietFacts(task, now, since, int64(after))); err != nil {
				workerPollerLog.Warn("raise quiet round notice", "job_id", task.ID, "error", err)
				if q.openWindow == nil {
					q.openWindow = make(map[string]time.Time)
				}
				q.openWindow[task.ID] = jobPrev
			}
		}
	}
	for id := range q.openWindow {
		if _, ok := active[id]; !ok {
			delete(q.openWindow, id)
		}
	}
}

// working excludes rounds that are parked, asking, held at an approval or
// waiting on a prerequisite: they are waiting on purpose, not quiet.
func (q *QuietRounds) working(ctx context.Context, task *api.WorkerTask) bool {
	if strings.TrimSpace(task.ParentSessionID) == "" {
		return false
	}
	switch task.Status {
	case api.WorkerStatusPending:
		return q.Waiting == nil || !q.Waiting(ctx, task)
	case api.WorkerStatusRunning:
		child := strings.TrimSpace(task.ChildSessionID)
		return child == "" || q.AwaitingApproval == nil || !q.AwaitingApproval(ctx, child)
	case api.WorkerStatusWaiting, api.WorkerStatusHeld, api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
		return false
	default:
		return false
	}
}

// quietSince is the later of the round's latest durable progress, its start,
// the end of its run's latest pause and this host's start, so time the host was
// down or the run was paused does not count. When latest progress cannot be
// read, it returns the error so the caller skips this round and keeps its
// threshold window open.
func (q *QuietRounds) quietSince(ctx context.Context, task *api.WorkerTask) (time.Time, error) {
	since := q.started
	if started := roundStartTime(task); started.After(since) {
		since = started
	}
	if run := strings.TrimSpace(task.WorkflowRunID); run != "" && q.PauseEnded != nil {
		if resumed := q.PauseEnded(ctx, run); resumed.After(since) {
			since = resumed
		}
	}
	if child := strings.TrimSpace(task.ChildSessionID); child != "" && q.Progress != nil {
		progressed, err := q.Progress(ctx, child)
		if err != nil {
			return time.Time{}, err
		}
		if progressed.After(since) {
			since = progressed
		}
	}
	return since, nil
}

func (q *QuietRounds) now() time.Time {
	if q.Now != nil {
		return q.Now()
	}
	return time.Now()
}

func roundStartTime(task *api.WorkerTask) time.Time {
	if task.StartedAt != nil {
		return *task.StartedAt
	}
	return task.CreatedAt
}

func quietFacts(task *api.WorkerTask, now, since time.Time, after int64) kick.WorkerRoundNoticeFacts {
	quiet := now.Sub(since)
	facts := kick.WorkerRoundNoticeFacts{
		JobID: task.ID, AgentType: task.AgentType, Kind: kick.RoundNoticeQuiet,
		ModelCalls: task.ToolLoopsUsed, QuietSince: since, QuietFor: quiet,
		Threshold: spawn.ReachedThreshold(int64(quiet), after),
	}
	switch {
	case task.Status == api.WorkerStatusPending:
		facts.InFlight = kick.RoundInFlightQueued
	case task.TurnToolCalls > task.TurnToolsDone:
		facts.InFlight = kick.RoundInFlightTools
		facts.ToolCalls, facts.ToolsDone = task.TurnToolCalls, task.TurnToolsDone
		facts.Tools = task.TurnTools
		if task.TurnStartedAt != nil {
			facts.ToolsFor = now.Sub(*task.TurnStartedAt)
		}
	default:
		facts.InFlight = kick.RoundInFlightModelCall
	}
	return facts
}
