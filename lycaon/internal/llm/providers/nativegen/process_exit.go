package nativegen

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"syscall"
	"time"

	execpkg "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/modelstore"
)

func (p *rpcProcess) notePhase(method string, target any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.phase = method
	if progress, ok := target.(*progressResult); method == "advance" && ok && progress.expected != nil {
		p.phase = "decode"
		if progress.expected.processed < progress.expected.prompt {
			p.phase = "prefill"
		}
	}
	if method == "load" {
		p.gpuStarted = true
	}
}

// settledPhase identifies where a child exited between completed commands.
func (p *rpcProcess) settledPhase(method string, target any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if method == "load" || method == "cancel" || method == "cancel_preparation" {
		p.phase = "idle"
	}
	if progress, ok := target.(*progressResult); ok && method == "advance" && progress.expected != nil {
		switch {
		case progress.Progress.StopReason != nil:
			p.phase = "idle"
		case progress.Progress.ProcessedPromptTokens >= progress.expected.prompt:
			p.phase = "decode"
		default:
			p.phase = "prefill"
		}
	}
}

// A shutdown denied device admission has sent no command. A child that
// already synchronized its last step can be retired intentionally at the
// host deadline. Interrupted device work still requires repair.
func (p *rpcProcess) retireIdleBeforeDispatch() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.phase == "idle" && !p.exited && p.cmd.Process.Kill() == nil {
		p.phase = "idle_retirement"
	}
}

// cancelKill records an intentional cancellation before terminating the child.
func (p *rpcProcess) cancelKill(err error) {
	p.mu.Lock()
	p.canceled = errors.Is(err, context.Canceled)
	p.mu.Unlock()
	p.kill()
}

func (p *rpcProcess) exitFailure() error {
	if p.exitErr != nil {
		return p.exitErr
	}
	return errors.New("native generation: process is closed")
}

func (p *rpcProcess) reap() {
	state, waitErr := execpkg.WaitPrepared(p.cmd)
	p.cleanup()
	_ = p.input.Close()

	p.mu.Lock()
	p.exited = true
	if p.attempt != nil {
		// Retirement concerns the process we killed, which may be the relay.
		status, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
		retiredIdle := p.phase == "idle_retirement" && ok && status.Signaled() && status.Signal() == os.Kill
		if p.gpuStarted && !p.canceled && !retiredIdle && (p.phase != "shutdown" || waitErr != nil) {
			p.exitErr = errors.Join(fmt.Errorf("native generation interrupted during %s: %w", p.phase, modelstore.ErrInterruptedMLXRuntime), p.attempt.Interrupt())
		} else {
			p.exitErr = p.attempt.Close()
		}
	}
	if state == nil {
		p.exitErr = errors.Join(p.exitErr, waitErr)
	}
	if p.exitErr != nil || waitErr != nil {
		revision := ""
		if p.lease != nil {
			revision = p.lease.Manifest.Revision
		}
		if state != nil && p.attempt != nil && errors.Is(p.exitErr, modelstore.ErrInterruptedMLXRuntime) {
			go recordCrashIncident(p.cmd.Path, p.cmd.Process.Pid, revision, p.phase, time.Now())
		}
		var exit any = waitErr
		if state != nil {
			exit = state.String()
		}
		slog.Warn("native generation process ended", "revision", revision, "phase", p.phase,
			"pid", p.cmd.Process.Pid, "exit", exit, "interrupted", errors.Is(p.exitErr, modelstore.ErrInterruptedMLXRuntime))
	}
	for _, reservation := range p.reservations {
		reservation.Release()
	}
	p.reservations = nil
	p.lease.Release()
	p.mu.Unlock()
	if p.callMu.TryLock() {
		p.closeOutput()
		p.callMu.Unlock()
	}
	close(p.done)
	p.callMu.Lock()
	p.closeOutput()
	p.callMu.Unlock()
}
