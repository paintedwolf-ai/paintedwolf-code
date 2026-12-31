package bgprocess

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	execution "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/pkg/api"
)

// ptyCloseTimeout covers termination and the final terminal read.
const ptyCloseTimeout = execution.TerminateGrace + DefaultPTYReadTimeout + 3*time.Second

// ClosePTY closes a terminal for input and output. On confirmed exit it removes
// the entry; when stop cannot be confirmed it returns immediately and retains
// the process record with unknown liveness until waitPTY settles it.
func (r *Terminal) ClosePTY(sessionID, handle string) (PTYCloseResult, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return PTYCloseResult{}, err
	}
	r.jobs.mu.Lock()
	kind := proc.kind
	r.jobs.mu.Unlock()
	if kind != processKindPTY {
		return PTYCloseResult{}, fmt.Errorf("%w: handle %s", ErrNotPTY, handle)
	}
	r.Lifecycle.killProcess(proc, TerminationStoppedByAgent)
	r.jobs.mu.Lock()
	unconfirmed := proc.livenessUnknown && !proc.hasExit
	r.jobs.mu.Unlock()
	if !unconfirmed {
		select {
		case <-proc.done:
		case <-time.After(ptyCloseTimeout):
		}
	}
	r.jobs.mu.Lock()
	unconfirmed = proc.livenessUnknown && !proc.hasExit
	hasExit := proc.hasExit
	exitCode := proc.exitCode
	out := PTYCloseResult{
		Running:  proc.running,
		Liveness: proc.livenessLocked(),
		Failure:  proc.failure,
		Boundary: proc.boundary,
		Report:   proc.facts.Report,
		Network:  proc.facts.MediatedNetwork(),
		Refusals: proc.facts.Refusals(),
	}
	r.jobs.mu.Unlock()
	if !unconfirmed {
		r.jobs.remove(strings.TrimSpace(sessionID), strings.TrimSpace(handle))
	}
	if hasExit {
		code := exitCode
		out.ExitCode = &code
	}
	return out, nil
}

// closePTY closes pty and records unknown liveness when the stop could not be
// confirmed, publishing a running-state update rather than an exit event.
func (r *Output) closePTY(ctx context.Context, proc *Process, pty execution.PTY) {
	if pty == nil {
		return
	}
	err := pty.Close()
	if r == nil || proc == nil {
		return
	}
	r.noteStopFailure(proc, err)
	if !errors.Is(err, execution.ErrStopUnconfirmed) {
		return
	}
	r.jobs.mu.Lock()
	if proc.hasExit || proc.livenessUnknown {
		r.jobs.mu.Unlock()
		return
	}
	proc.livenessUnknown = true
	var (
		procEv    api.BackgroundProcessEvent
		emitProc  bool
		projEv    api.ProjectBackgroundEvent
		emitProj  bool
		publish   = r.publish
		publishPr = r.publishProject
	)
	if !proc.silent && !proc.discarded {
		emitProc = publish != nil
		procEv = api.BackgroundProcessEvent{
			ProcessID: proc.Handle,
			SessionID: proc.SessionID,
			Stream:    "status",
			EndOffset: proc.buffer.NextCursor(),
			Running:   proc.running,
			Liveness:  proc.livenessLocked(),
		}
		projEv, emitProj = r.jobs.updateProjectLivenessLocked(proc)
	}
	r.jobs.mu.Unlock()
	if emitProj && publishPr != nil {
		publishPr(ctx, projEv)
	}
	if emitProc {
		proc.publishMu.Lock()
		r.jobs.mu.Lock()
		stillLive := !proc.hasExit && !proc.terminalPublished && proc.running && !proc.discarded
		if stillLive {
			procEv.EndOffset = proc.buffer.NextCursor()
		}
		r.jobs.mu.Unlock()
		if stillLive {
			publish(ctx, proc.ProjectID, proc.SessionID, procEv)
		}
		proc.publishMu.Unlock()
	}
}

// noteStopFailure records what the stop of a terminal could not end.
func (r *Output) noteStopFailure(proc *Process, err error) {
	if !errors.Is(err, execution.ErrStopIncomplete) {
		return
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	r.jobs.noteStopLocked(proc, err)
	if proc.failure == nil {
		proc.failure = hostcmd.ExecFailureOf(err)
	}
}

func (r *Terminal) pumpPTY(ctx context.Context, proc *Process) {
	if proc == nil || proc.pty == nil {
		return
	}
	defer close(proc.ptyOutputDone)
	buf := make([]byte, 4096)
	for {
		n, err := proc.pty.Read(buf)
		if n > 0 {
			cursor := proc.buffer.Append("stdout", buf[:n])
			// Tee into the vt screen without touching terminal_read's cursor.
			if proc.screen != nil {
				proc.screen.Write(buf[:n])
			}
			r.Output.publishStream(ctx, proc, "stdout", cursor)
		}
		if err != nil {
			return
		}
	}
}

func (r *Terminal) waitPTY(ctx context.Context, proc *Process) {
	if proc == nil || proc.pty == nil {
		return
	}
	waitErr := proc.pty.Wait()
	r.jobs.mu.Lock()
	proc.settling = true
	finishedAt := time.Now().UTC()
	r.jobs.mu.Unlock()
	// Process exit can precede the final terminal read.
	select {
	case <-proc.ptyOutputDone:
	case <-time.After(DefaultPTYReadTimeout):
		r.Output.closePTY(ctx, proc, proc.pty)
		<-proc.ptyOutputDone
	}
	r.Output.closePTY(ctx, proc, proc.pty)
	r.Output.finishOutput(ctx, proc)
	exitCode := 0
	if waitErr != nil {
		var exitErr *exec.ExitError
		if errors.As(waitErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			exitCode = -1
		}
	}
	r.jobs.mu.Lock()
	alreadyClosed := false
	select {
	case <-proc.done:
		alreadyClosed = true
	default:
		proc.running = false
		proc.hasExit = true
		proc.livenessUnknown = false
		proc.exitCode = exitCode
		proc.finishedAt = finishedAt
		if !proc.stopped || proc.reason == "" {
			proc.reason = TerminationExited
		}
		if len(proc.Stages) == 1 {
			code := exitCode
			proc.Stages[0].ExitCode = &code
		}
	}
	r.jobs.mu.Unlock()
	if alreadyClosed {
		return
	}
	r.jobs.mu.Lock()
	r.jobs.pruneCompletedLocked(proc.SessionID)
	r.jobs.mu.Unlock()
	if proc.screen != nil {
		final := proc.screen.snapshot()
		r.jobs.mu.Lock()
		proc.finalScreen = &final
		r.jobs.mu.Unlock()
	}
	if proc.screen != nil {
		proc.screen.Close()
	}

	r.Output.publishTerminal(ctx, proc)
	r.sweeper.onJobEnded()
	close(proc.done)
}
