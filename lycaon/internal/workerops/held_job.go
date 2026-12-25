package workerops

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// heldJobCleanupTimeout bounds canceling a held job after its caller has gone.
const heldJobCleanupTimeout = 5 * time.Second

// ErrHeldJobLeft reports a job that could be neither started nor canceled.
var ErrHeldJobLeft = errors.New("held job left behind")

// ErrRoundCanceled reports a round whose job was canceled, so that it cannot
// be started.
var ErrRoundCanceled = errors.New("the round's job was canceled")

// HeldJobs starts or cancels a job that was enqueued held.
type HeldJobs interface {
	// ReleaseAdmitted lets a job start whose round is recorded. It leaves a
	// job that started already as it is, and refuses a canceled one with
	// ErrRoundCanceled.
	ReleaseAdmitted(ctx context.Context, jobID string) error
	Cancel(ctx context.Context, jobID string, result *api.WorkerResult) error
}

// StartHeldJob records what ties a held job to its worker and then lets it
// start. A job that is refused its record or its start is canceled: nothing
// else would ever end it. A job that already has a round is that round's.
func StartHeldJob(ctx context.Context, jobs HeldJobs, jobID string, record func() error) error {
	err := record()
	if err == nil {
		err = jobs.ReleaseAdmitted(ctx, jobID)
	}
	if err == nil || errors.Is(err, workerrecords.ErrJobHasRound) {
		return err
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), heldJobCleanupTimeout)
	defer cancel()
	if cancelErr := jobs.Cancel(cleanupCtx, jobID, nil); cancelErr != nil {
		slog.ErrorContext(ctx, "cancel a held job that did not start", "component", "worker", "job_id", jobID, "err", cancelErr)
		return errors.Join(err, fmt.Errorf("%w: %w", ErrHeldJobLeft, cancelErr))
	}
	return err
}
