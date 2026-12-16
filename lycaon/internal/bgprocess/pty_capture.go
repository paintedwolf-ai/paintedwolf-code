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
	Screen   ScreenSnapshot
	ExitCode int
	TimedOut bool
	Boundary confine.Boundary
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
	handle, err := r.startPTY(ctx, sessionID, rootSessionID, projectID, req, runner, winsize, facts, true, nil)
	if err != nil {
		return PTYCaptureResult{}, err
	}
	defer r.jobs.remove(strings.TrimSpace(sessionID), strings.TrimSpace(handle))
	finished, err := r.Lifecycle.Await(ctx, sessionID, handle, ptyCaptureLimit)
	if err != nil {
		if proc, lookupErr := r.jobs.lookup(sessionID, handle); lookupErr == nil {
			r.Lifecycle.killProcess(proc, TerminationReasonFromContext(ctx, TerminationStoppedByAgent))
		}
		return PTYCaptureResult{}, err
	}
	var timedOutScreen *ScreenSnapshot
	if !finished {
		proc, lookupErr := r.jobs.lookup(sessionID, handle)
		if lookupErr != nil {
			return PTYCaptureResult{}, lookupErr
		}
		preStop, snapshotErr := r.SnapshotPTY(ctx, sessionID, handle, PTYReadOpts{
			Idle: DefaultPTYIdle, Timeout: DefaultPTYReadTimeout,
		})
		if snapshotErr != nil {
			return PTYCaptureResult{}, snapshotErr
		}
		timedOutScreen = &preStop.Screen
		r.Lifecycle.killProcess(proc, TerminationTimedOut)
		select {
		case <-proc.done:
		case <-time.After(2 * time.Second):
			return PTYCaptureResult{}, fmt.Errorf("sealed pty did not stop after timeout")
		}
	}
	snapshot, err := r.SnapshotPTY(ctx, sessionID, handle, PTYReadOpts{
		Idle: DefaultPTYIdle, Timeout: DefaultPTYReadTimeout,
	})
	if err != nil {
		return PTYCaptureResult{}, err
	}
	if timedOutScreen != nil {
		snapshot.Screen = *timedOutScreen
	}
	exitCode := -1
	if snapshot.ExitCode != nil {
		exitCode = *snapshot.ExitCode
	}
	return PTYCaptureResult{
		Screen: snapshot.Screen, ExitCode: exitCode, TimedOut: !finished,
		Boundary: confine.BoundaryOf(req.Launch.Confinement),
	}, nil
}
