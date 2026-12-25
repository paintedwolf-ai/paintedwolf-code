package worker

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// BlockedPrerequisite is a waiting job whose producer can no longer supply
// it. Reason is closed, rejected or failed.
type BlockedPrerequisite struct {
	ConsumerJobID string
	ProducerJobID string
	Reason        string
}

// BlockedPrerequisites tells a coordinator, once per waiting job, that a
// prerequisite it waits on can no longer be met. The job keeps waiting until
// the coordinator starts a replacement or withdraws it.
type BlockedPrerequisites struct {
	List       func(ctx context.Context) ([]BlockedPrerequisite, error)
	Unreadable func(ctx context.Context) ([]string, error)
	Jobs       interface {
		ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
	}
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
	if b.Unreadable != nil {
		if unreadable, err := b.Unreadable(ctx); err != nil {
			workerPollerLog.Warn("list unreadable prerequisite producers", "error", err)
		} else {
			for _, producerID := range unreadable {
				var readErr error
				if b.Jobs != nil {
					_, _, readErr = b.Jobs.ReadTask(ctx, producerID)
				}
				if readErr == nil {
					readErr = db.ErrDamaged
				}
				b.damaged.LeaveOut(ctx, producerID, "a prerequisite worker job cannot be read and is left out until it is repaired",
					"job_id", producerID, "error", readErr)
			}
		}
	}
	blocked, err := b.List(ctx)
	if err != nil {
		workerPollerLog.Warn("list blocked prerequisites", "error", err)
		return
	}
	for _, p := range blocked {
		if !b.first(p.ConsumerJobID) {
			continue
		}
		if b.Jobs != nil && strings.TrimSpace(p.ProducerJobID) != "" {
			if _, _, err := b.Jobs.ReadTask(ctx, p.ProducerJobID); err != nil {
				b.forget(p.ConsumerJobID)
				if db.IsDamaged(err) {
					b.damaged.LeaveOut(ctx, p.ProducerJobID, "a prerequisite worker job cannot be read and is left out until it is repaired",
						"job_id", p.ProducerJobID, "consumer_job_id", p.ConsumerJobID, "error", err)
					continue
				}
				workerPollerLog.Warn("read blocked prerequisite producer", "job_id", p.ProducerJobID, "error", err)
				continue
			}
			b.damaged.Read(p.ProducerJobID)
		}
		task, ok, err := b.Jobs.ReadTask(ctx, p.ConsumerJobID)
		if err != nil {
			b.forget(p.ConsumerJobID)
			workerPollerLog.Warn("read blocked worker job", "job_id", p.ConsumerJobID, "error", err)
			continue
		}
		if !ok || strings.TrimSpace(task.ParentSessionID) == "" {
			continue
		}
		b.Notify(ctx, task.ParentSessionID, p.ConsumerJobID, p.ProducerJobID, p.Reason)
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

// forget lets a later check raise the job's notice.
func (b *BlockedPrerequisites) forget(jobID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.raised, jobID)
}
