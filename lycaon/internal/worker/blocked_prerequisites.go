package worker

import (
	"context"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

// BlockedPrerequisiteReason classifies why a waiting job's prerequisite cannot
// currently be met.
type BlockedPrerequisiteReason string

const (
	BlockedPrerequisiteFailed   BlockedPrerequisiteReason = "failed"
	BlockedPrerequisiteClosed   BlockedPrerequisiteReason = "closed"
	BlockedPrerequisiteRejected BlockedPrerequisiteReason = "rejected"
	BlockedPrerequisiteShelved  BlockedPrerequisiteReason = "shelved"
)

// BlockedPrerequisite is a waiting job whose producer cannot currently supply
// it. Reason is one of the BlockedPrerequisite* constants.
type BlockedPrerequisite struct {
	ConsumerJobID string
	ProducerJobID string
	Reason        string
}

type blockedNoticeKey struct {
	consumer string
	producer string
	reason   string
}

// BlockedPrerequisites tells a coordinator, once per active blocked
// prerequisite, that a prerequisite a waiting job depends on can no longer be
// met. The job keeps waiting until the coordinator starts a replacement or
// withdraws it.
type BlockedPrerequisites struct {
	List func(ctx context.Context) ([]BlockedPrerequisite, error)
	Jobs interface {
		ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
	}
	// Notify records and delivers the notice. One that fails is raised again.
	Notify func(ctx context.Context, parentID, consumerJobID, producerJobID, reason string) error

	mu     sync.Mutex
	raised map[blockedNoticeKey]bool
}

// Check raises a notice for each newly blocked waiting job prerequisite.
func (b *BlockedPrerequisites) Check(ctx context.Context) {
	if b == nil || b.List == nil || b.Notify == nil {
		return
	}
	blocked, err := b.List(ctx)
	if err != nil {
		workerPollerLog.Warn("list blocked prerequisites", "error", err)
		return
	}
	active := make(map[blockedNoticeKey]struct{}, len(blocked))
	for _, p := range blocked {
		active[blockedNoticeKey{consumer: p.ConsumerJobID, producer: p.ProducerJobID, reason: p.Reason}] = struct{}{}
	}
	b.prune(active)
	for _, p := range blocked {
		key := blockedNoticeKey{consumer: p.ConsumerJobID, producer: p.ProducerJobID, reason: p.Reason}
		if !b.first(key) {
			continue
		}
		task, ok, err := b.Jobs.ReadTask(ctx, p.ConsumerJobID)
		if err != nil {
			b.forget(key)
			workerPollerLog.Warn("read blocked worker job", "job_id", p.ConsumerJobID, "error", err)
			continue
		}
		if !ok || strings.TrimSpace(task.ParentSessionID) == "" {
			continue
		}
		if err := b.Notify(ctx, task.ParentSessionID, p.ConsumerJobID, p.ProducerJobID, p.Reason); err != nil {
			workerPollerLog.Warn("raise blocked prerequisite", "worker_job_id", p.ConsumerJobID, "error", err)
			b.forget(key)
		}
	}
}

func (b *BlockedPrerequisites) prune(active map[blockedNoticeKey]struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for key := range b.raised {
		if _, ok := active[key]; !ok {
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
