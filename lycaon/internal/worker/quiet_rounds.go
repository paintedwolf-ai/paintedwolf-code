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

	started  time.Time
	lastPass time.Time
	// unraised holds, for each job whose notice failed, the check its window
	// still starts from.
	unraised map[string]time.Time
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
	unraised := q.unraised
	q.unraised = map[string]time.Time{}
	for i := range jobs {
		task := &jobs[i]
		if !q.working(ctx, task) {
			continue
		}
		since, from := q.quietSince(ctx, task), prev
		if failed, ok := unraised[task.ID]; ok {
			from = failed
		}
		if !spawn.ThresholdCrossed(int64(from.Sub(since)), int64(now.Sub(since)), int64(after)) {
			continue
		}
		if err := q.Notify(ctx, task.ParentSessionID, quietFacts(task, now, since, int64(after))); err != nil {
			workerPollerLog.Warn("raise quiet round notice", "worker_job_id", task.ID, "error", err)
			q.unraised[task.ID] = from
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
// down or the run was paused does not count.
func (q *QuietRounds) quietSince(ctx context.Context, task *api.WorkerTask) time.Time {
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
		if progressed, err := q.Progress(ctx, child); err == nil && progressed.After(since) {
			since = progressed
		}
	}
	return since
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
