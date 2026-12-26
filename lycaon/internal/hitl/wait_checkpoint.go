package hitl

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workcount"
)

const checkpointPollInterval = 200 * time.Millisecond

type checkpointWaitNotificationKey struct{}

// WithCheckpointWaitNotification observes the checkpoint a caller waits on.
func WithCheckpointWaitNotification(ctx context.Context, notify func(context.Context, string)) context.Context {
	return context.WithValue(ctx, checkpointWaitNotificationKey{}, notify)
}

type checkpointPoller interface {
	PollCheckpoint(ctx context.Context, checkpointID string) (*CheckpointResponse, error)
}

// checkpointWaitObserver brackets the time an execution blocks on a person.
type checkpointWaitObserver interface {
	ObserveCheckpointWait(ctx context.Context, checkpointID string) (end func())
}

type checkpointExecutionKey struct{}

// WithCheckpointExecution brackets a blocked execution with release and resume
// of its capacity. A resolved answer cannot reach the caller until resume wins.
func WithCheckpointExecution(ctx context.Context, wait func(context.Context, string) (func(context.Context) error, error)) context.Context {
	return context.WithValue(ctx, checkpointExecutionKey{}, wait)
}

// WaitForCheckpoint polls until the checkpoint leaves pending, on WaitContext.
// A poller that observes waits sees the whole blocked interval.
func WaitForCheckpoint(ctx context.Context, poller checkpointPoller, checkpointID string) (result *CheckpointResponse, err error) {
	defer beginHumanWait(ctx)()
	if wait, ok := ctx.Value(checkpointExecutionKey{}).(func(context.Context, string) (func(context.Context) error, error)); ok {
		resume, waitErr := wait(ctx, checkpointID)
		if waitErr != nil {
			return nil, waitErr
		}
		defer func() {
			if ctx.Err() != nil {
				result = nil
				err = ctx.Err()
				return
			}
			if resumeErr := resume(ctx); resumeErr != nil {
				result = nil
				err = resumeErr
			}
		}()
	}
	if notify, _ := ctx.Value(checkpointWaitNotificationKey{}).(func(context.Context, string)); notify != nil {
		notify(ctx, checkpointID)
	}
	if checkpoints, ok := poller.(*Checkpoints); ok {
		defer checkpoints.Sessions.ObserveCheckpointWait(ctx, checkpointID)()
	} else if observer, ok := poller.(checkpointWaitObserver); ok {
		defer observer.ObserveCheckpointWait(ctx, checkpointID)()
	}
	ctx = WaitContext(ctx)
	ticker := time.NewTicker(checkpointPollInterval)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "hitl.WaitForCheckpoint", checkpointPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			tick.Wake()
			resp, err := poller.PollCheckpoint(ctx, checkpointID)
			if err != nil {
				if isRetryableCheckpointPollError(err) {
					continue
				}
				if errors.Is(err, ErrCheckpointNotFound) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return nil, err
				}
				return nil, fmt.Errorf("%w: %w", ErrCheckpointUnreadable, err)
			}
			if resp != nil && resp.Status != DecisionStatusPending {
				return resp, nil
			}
		}
	}
}

func isRetryableCheckpointPollError(err error) bool {
	return errors.Is(err, ErrCheckpointPollTransient) || db.IsTransientLock(err)
}
