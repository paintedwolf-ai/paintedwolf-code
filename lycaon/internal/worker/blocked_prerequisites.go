package worker

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
)

type blockedNoticeKey struct {
	consumer string
	producer string
	reason   string
	// blocking is the latest round of the producer, whose end blocks.
	blocking string
}

// BlockedPrerequisites tells a coordinator, once per active block, that a
// prerequisite it waits on can no longer be met. The job keeps waiting until
// the coordinator starts a replacement or withdraws it.
type BlockedPrerequisites struct {
	List func(context.Context, db.WorkerPrerequisiteStatesParams) ([]db.WorkerPrerequisiteStatesRow, error)
	// Notify records and delivers the notice. One that fails is raised again.
	Notify func(ctx context.Context, parentID, consumerJobID, producerJobID, blockingJobID, reason string) error

	mu      sync.Mutex
	raised  map[blockedNoticeKey]bool
	damaged db.DamagedRows
}

// Check raises a notice for each newly blocked waiting job and names
// prerequisite producers whose stored fields cannot be read.
func (b *BlockedPrerequisites) Check(ctx context.Context) {
	if b == nil || b.List == nil || b.Notify == nil {
		return
	}
	rows, err := b.List(ctx, db.WorkerPrerequisiteStatesParams{})
	if err != nil {
		workerPollerLog.Warn("list worker prerequisites", "error", err)
		return
	}
	active := make(map[blockedNoticeKey]bool)
	for _, row := range rows {
		fact := jobstate.Prerequisite(row)
		if fact.Damage != nil {
			b.damaged.LeaveOut(ctx, row.CurrentJobID, "a prerequisite worker job cannot be read and is left out until it is repaired",
				"job_id", row.CurrentJobID, "consumer_job_id", row.ConsumerID, "error", fact.Damage)
			continue
		}
		b.damaged.Read(row.CurrentJobID)
		parent := db.StringFromNull(row.ParentSessionID)
		if fact.Reason == "" || parent == "" {
			continue
		}
		key := blockedNoticeKey{consumer: row.ConsumerID, producer: row.ID, blocking: row.CurrentJobID, reason: fact.Reason}
		active[key] = true
		if b.first(key) {
			if err := b.Notify(ctx, parent, key.consumer, key.producer, key.blocking, key.reason); err != nil {
				workerPollerLog.Warn("raise blocked prerequisite", "worker_job_id", key.consumer, "error", err)
				b.forget(key)
			}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range b.raised {
		if !active[key] {
			delete(b.raised, key)
		}
	}
}

// first reports whether this process has not yet raised the notice for key.
func (b *BlockedPrerequisites) first(key blockedNoticeKey) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.raised == nil {
		b.raised = map[blockedNoticeKey]bool{}
	}
	if b.raised[key] {
		return false
	}
	b.raised[key] = true
	return true
}

// forget lets a later check raise the notice for key.
func (b *BlockedPrerequisites) forget(key blockedNoticeKey) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.raised, key)
}
