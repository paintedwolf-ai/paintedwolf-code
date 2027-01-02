package bgprocess

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
)

// PTYCaptureResult holds output from one sealed terminal run.
type PTYCaptureResult struct {
	Screen        ScreenSnapshot
	OutputSettled bool
	ExitCode      int
	TimedOut      bool
	Boundary      confine.Boundary
}

// ptyCaptureLimit is when a capture whose command has not exited takes the
// screen and stops it.
const ptyCaptureLimit = 2 * time.Minute

// RunPTYCapture executes one command and discards its terminal handle.
func (r *Terminal) RunPTYCapture(
	ctx context.Context,
	sessionID, rootSessionID, projectID string,
	req hostcmd.Request,
	runner *hostcmd.Runner,
	winsize lycexec.WinSize,
	facts confine.SpawnFacts,
) (PTYCaptureResult, error) {
	return r.runPTYCapture(ctx, sessionID, rootSessionID, projectID, req, runner, winsize, facts, ptyCaptureLimit)
}

func (r *Terminal) runPTYCapture(
	ctx context.Context,
	sessionID, rootSessionID, projectID string,
	req hostcmd.Request,
	runner *hostcmd.Runner,
	winsize lycexec.WinSize,
	facts confine.SpawnFacts,
	limit time.Duration,
) (PTYCaptureResult, error) {
	handle, err := r.startPTY(ctx, sessionID, rootSessionID, projectID, req, runner, winsize, facts, true)
	if err != nil {
		return PTYCaptureResult{}, err
	}
	defer r.jobs.remove(strings.TrimSpace(sessionID), strings.TrimSpace(handle))
	return r.finishPTYCapture(ctx, sessionID, handle, limit)
}

func (r *Terminal) finishPTYCapture(ctx context.Context, sessionID, handle string, limit time.Duration) (PTYCaptureResult, error) {
	stopAndWait := func(reason TerminationReason) error {
		proc, lookupErr := r.jobs.lookup(sessionID, handle)
		if lookupErr != nil {
			return nil //nolint:nilerr // A process that left the table has nothing to stop.
		}
		r.Lifecycle.killProcess(proc, reason)
		r.jobs.mu.Lock()
		draining := proc.settling && !proc.stopped
		r.jobs.mu.Unlock()
		if draining {
			// Exit already won. Let waitPTY finish its bounded terminal drain.
			select {
			case <-proc.done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		select {
		case <-proc.done:
			return nil
		case <-time.After(2 * time.Second):
			return fmt.Errorf("sealed pty did not stop after %s", reason)
		}
	}
	stopReason := TerminationReasonFromContext(ctx, TerminationStopped)
	defer func() {
		_ = stopAndWait(stopReason)
	}()
	finished, err := r.Lifecycle.Await(ctx, sessionID, handle, limit)
	if err != nil {
		_ = stopAndWait(TerminationReasonFromContext(ctx, TerminationStopped))
		return PTYCaptureResult{}, err
	}
	var timedOutScreen *ScreenSnapshot
	var timedOutSettled bool
	if !finished {
		stopReason = TerminationTimedOut
		proc, lookupErr := r.jobs.lookup(sessionID, handle)
		if lookupErr != nil {
			return PTYCaptureResult{}, lookupErr
		}
		preStop, snapshotErr := r.SnapshotPTY(ctx, sessionID, handle, PTYReadOpts{
			Idle: DefaultPTYIdle, Timeout: DefaultPTYReadTimeout,
		})
		if stopErr := stopAndWait(TerminationTimedOut); stopErr != nil {
			if snapshotErr != nil {
				return PTYCaptureResult{}, snapshotErr
			}
			return PTYCaptureResult{}, fmt.Errorf("sealed pty did not stop after timeout")
		}
		r.jobs.mu.Lock()
		timedOut := proc.reason == TerminationTimedOut
		r.jobs.mu.Unlock()
		if timedOut {
			if snapshotErr != nil {
				return PTYCaptureResult{}, snapshotErr
			}
			timedOutScreen = &preStop.Screen
			timedOutSettled = preStop.OutputSettled
		}
	}
	snapshot, err := r.SnapshotPTY(ctx, sessionID, handle, PTYReadOpts{
		Idle: DefaultPTYIdle, Timeout: DefaultPTYReadTimeout,
	})
	if err != nil {
		return PTYCaptureResult{}, err
	}
	outputSettled := snapshot.OutputSettled
	if timedOutScreen != nil {
		snapshot.Screen = *timedOutScreen
		outputSettled = timedOutSettled
	}
	exitCode := -1
	if snapshot.ExitCode != nil {
		exitCode = *snapshot.ExitCode
	}
	return PTYCaptureResult{
		Screen: snapshot.Screen, OutputSettled: outputSettled, ExitCode: exitCode, TimedOut: timedOutScreen != nil,
		Boundary: snapshot.Boundary,
	}, nil
}
