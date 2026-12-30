package worker

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
)

// BlockedPrerequisites tells a coordinator, once per waiting job, that a
// prerequisite it waits on can no longer be met. The job keeps waiting until
// the coordinator starts a replacement or withdraws it.
type BlockedPrerequisites struct {
	List   func(context.Context, db.WorkerPrerequisiteStatesParams) ([]db.WorkerPrerequisiteStatesRow, error)
	Notify func(ctx context.Context, parentID, consumerJobID, producerJobID, reason string)

	mu      sync.Mutex
	raised  map[string]bool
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
	for _, row := range rows {
		fact := jobstate.Prerequisite(row)
		if fact.Damage != nil {
			b.damaged.LeaveOut(ctx, row.CurrentJobID, "a prerequisite worker job cannot be read and is left out until it is repaired",
				"job_id", row.CurrentJobID, "consumer_job_id", row.ConsumerID, "error", fact.Damage)
			continue
		}
		b.damaged.Read(row.CurrentJobID)
		parent := db.StringFromNull(row.ParentSessionID)
		if fact.Reason != "" && parent != "" && b.first(row.ConsumerID) {
			b.Notify(ctx, parent, row.ConsumerID, row.CurrentJobID, fact.Reason)
		}
	}
}

// first reports whether this process has not yet raised the job's notice.
func (b *BlockedPrerequisites) first(jobID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.raised == nil {
		b.raised = map[string]bool{}
	}
	if b.raised[jobID] {
		return false
	}
	b.raised[jobID] = true
	return true
}
