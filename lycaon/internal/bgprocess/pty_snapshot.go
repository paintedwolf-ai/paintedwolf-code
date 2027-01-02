package bgprocess

import (
	"context"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/pkg/api"
)

// PTYSnapshotResult is a non-consuming terminal snapshot.
type PTYSnapshotResult struct {
	Screen        ScreenSnapshot
	OutputSettled bool
	Running       bool
	Liveness      api.JobLiveness
	ExitCode      *int
	Boundary      confine.Boundary
	Report        confine.Report
	Network       []confine.EgressHost
	Refusals      confine.SandboxRefusals
}

// SnapshotPTY waits for output quiescence up to Timeout without consuming
// output and reports whether output had settled when the screen was taken.
func (r *Terminal) SnapshotPTY(ctx context.Context, sessionID, handle string, opts PTYReadOpts) (PTYSnapshotResult, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return PTYSnapshotResult{}, err
	}
	r.jobs.mu.Lock()
	kind := proc.kind
	screen := proc.screen
	r.jobs.mu.Unlock()
	if kind != processKindPTY {
		return PTYSnapshotResult{}, fmt.Errorf("%w: handle %s", ErrNotPTY, handle)
	}
	if screen == nil {
		return PTYSnapshotResult{}, fmt.Errorf("handle %s has no vt screen", handle)
	}

	idle := opts.Idle
	if idle <= 0 {
		idle = DefaultPTYIdle
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultPTYReadTimeout
	}
	if opts.WaitForOutput {
		r.waitPTYOutput(ctx, proc, timeout)
	}
	settled, settledCursor := r.waitPTYQuiescence(ctx, proc, idle, timeout)

	r.jobs.mu.Lock()
	finalScreen := proc.finalScreen
	r.jobs.mu.Unlock()
	var snap ScreenSnapshot
	if finalScreen != nil {
		snap = *finalScreen
	} else {
		snap = screen.snapshot()
	}
	r.jobs.mu.Lock()
	exited := proc.hasExit || proc.livenessUnknown
	if !exited && proc.buffer != nil && proc.buffer.NextCursor() != settledCursor {
		settled = false
	}
	out := PTYSnapshotResult{
		Screen:        snap,
		OutputSettled: settled || exited,
		Running:       proc.running,
		Liveness:      proc.livenessLocked(),
		Boundary:      proc.boundary,
		Report:        proc.facts.Report,
		Network:       proc.facts.MediatedNetwork(),
		Refusals:      proc.facts.Refusals(),
	}
	if proc.hasExit {
		code := proc.exitCode
		out.ExitCode = &code
	}
	r.jobs.mu.Unlock()
	projected, projectErr := r.Output.ProjectScreen(ctx, processCaptureScope(proc), snap)
	if projectErr != nil {
		return PTYSnapshotResult{}, fmt.Errorf("project terminal capture: %w", projectErr)
	}
	out.Screen = projected
	return out, nil
}

// waitPTYQuiescence watches the main ring-buffer cursor; it does not drain
// or advance terminal_read's high-water mark. It returns whether output reached
// the idle window (or the process exited) before timeout, and the cursor seen.
func (r *Terminal) waitPTYQuiescence(ctx context.Context, proc *Process, idle, timeout time.Duration) (bool, int64) {
	if proc == nil || proc.buffer == nil {
		return true, 0
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(ptyReadPoll)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "bgprocess.Terminal.waitPTYQuiescence", ptyReadPoll)
	defer tick.Stop()
	last := proc.buffer.NextCursor()
	lastGrowth := time.Now()
	for {
		cur := proc.buffer.NextCursor()
		if cur != last {
			last = cur
			lastGrowth = time.Now()
		}
		r.jobs.mu.Lock()
		exited := proc.hasExit || proc.livenessUnknown
		r.jobs.mu.Unlock()
		if exited {
			return true, cur
		}
		if time.Since(lastGrowth) >= idle {
			return true, cur
		}
		if !time.Now().Before(deadline) {
			return false, cur
		}
		remain := time.Until(deadline)
		if remain <= 0 {
			return false, cur
		}
		select {
		case <-proc.done:
			return true, proc.buffer.NextCursor()
		case <-ticker.C:
			tick.Wake()
		case <-time.After(remain):
			cur := proc.buffer.NextCursor()
			r.jobs.mu.Lock()
			exited := proc.hasExit || proc.livenessUnknown
			r.jobs.mu.Unlock()
			if exited {
				return true, cur
			}
			if cur == last && time.Since(lastGrowth) >= idle {
				return true, cur
			}
			return false, cur
		}
	}
}

// waitPTYOutput blocks until the main buffer grows, the process exits, or
// timeout — used for first-frame snapshots right after terminal_open.
func (r *Terminal) waitPTYOutput(ctx context.Context, proc *Process, timeout time.Duration) {
	if proc == nil || proc.buffer == nil {
		return
	}
	if timeout <= 0 {
		timeout = DefaultPTYReadTimeout
	}
	deadline := time.Now().Add(timeout)
	start := proc.buffer.NextCursor()
	ticker := time.NewTicker(ptyReadPoll)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "bgprocess.Terminal.waitPTYOutput", ptyReadPoll)
	defer tick.Stop()
	for {
		r.jobs.mu.Lock()
		exited := proc.hasExit || proc.livenessUnknown
		r.jobs.mu.Unlock()
		if exited || proc.buffer.NextCursor() > start || time.Now().After(deadline) {
			return
		}
		remain := time.Until(deadline)
		select {
		case <-proc.done:
			return
		case <-ticker.C:
			tick.Wake()
		case <-time.After(remain):
			return
		}
	}
}
