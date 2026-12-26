package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// jobChanges publishes derived board state after durable job transitions.
type jobChanges struct {
	store     *SQLStore
	publisher *events.Publisher
}

func (c *jobChanges) board(ctx context.Context, task api.WorkerTask) {
	if c.publisher == nil {
		return
	}
	c.publisher.PublishBoard(ctx, strings.TrimSpace(task.ProjectID), strings.TrimSpace(task.ParentSessionID))
}

// byID is for a caller that never held the job.
func (c *jobChanges) byID(ctx context.Context, jobID string) {
	// Read the committed job even if its caller has canceled.
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sqlQueueGetTimeout)
	defer cancel()
	task, _, err := c.store.readTask(lookupCtx, jobID)
	if task, err = jobstate.Readable(task, err); err == nil && task != nil {
		c.board(ctx, *task)
	}
}
