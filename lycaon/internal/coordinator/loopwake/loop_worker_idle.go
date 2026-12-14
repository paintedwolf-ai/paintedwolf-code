package loopwake

import (
	"context"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// ParentWorkerReading reads the shared parent-scoped worker reading and durable
// generation for a coordinator session.
type ParentWorkerReading func(ctx context.Context, sess *api.Session) (workeroutcomes.ParentReading, error)

// WorkerCycleIdle excludes the job whose terminal summary is landing.
type WorkerCycleIdle func(ctx context.Context, sess *api.Session, completingJobID string) (bool, error)

// Terminal acknowledgement satisfies subscribed waits, including on cancellation.
