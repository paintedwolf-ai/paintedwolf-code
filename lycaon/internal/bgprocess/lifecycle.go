package bgprocess

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// processCloseTimeout bounds shutdown even when a leader cannot be killed.
const processCloseTimeout = exec.TerminateGrace + exec.PipelineWaitDelay + 3*time.Second

// Promote makes a job visible and publishes buffered output and any observed exit.
// A running job whose folder, chat or project is being torn down is stopped
// instead, and the caller gets ErrTeardownInProgress.
func (r *Output) Promote(ctx context.Context, sessionID, handle string) error {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return err
	}
	r.jobs.mu.Lock()
	shown := !proc.silent
	r.jobs.mu.Unlock()
	if shown {
		return nil
	}
	if err := r.runs.Background(ctx, proc.run); err != nil {
		slog.ErrorContext(ctx, "record backgrounded process", "session_id", proc.SessionID, "handle", proc.Handle, "err", err)
	}
	r.jobs.mu.Lock()
	if !proc.silent {
		r.jobs.mu.Unlock()
		return nil
	}
	proc.silent = false
	workDir := r.jobs.workDirs[proc.Handle]
	teardownReason, admitted := r.jobs.checkAdmissionLocked(proc.ProjectID, proc.SessionID, proc.RootSessionID, Folder{RootID: proc.rootID, Dir: workDir})
	var (
		killAsync  *exec.AsyncPipeline
		killPTY    exec.PTY
		killScreen *ptyScreen
		killCancel context.CancelFunc
	)
	if !admitted && proc.running && !proc.settling && !proc.stopped {
		proc.stopped = true
		proc.reason = teardownReason
		killAsync = proc.async
		killPTY = proc.pty
		killScreen = proc.screen
		killCancel = proc.cancel
	}
	running := proc.running && admitted
	var refusal error
	if !admitted && proc.running {
		refusal = r.jobs.teardownErrorLocked(proc.ProjectID, teardownReason)
	}
	startEv, emitStart := r.jobs.indexProjectProcessLocked(proc)
	publishProject := r.publishProject
	r.jobs.mu.Unlock()
	if !admitted {
		if killAsync != nil {
			killAsync.Kill()
		}
		if killPTY != nil {
			r.closePTY(ctx, proc, killPTY)
		}
		if killScreen != nil {
			killScreen.Close()
		}
		if killCancel != nil {
			killCancel()
		}
	}
	if emitStart && publishProject != nil {
		publishProject(ctx, startEv)
	}
	r.notifyChanged(ctx, proc.SessionID, proc.Handle, true)
	if running {
		r.sweeper.onJobStarted() //nolint:contextcheck // The sweeper loop outlives this call and holds its own context.
	}
	if r.publish != nil {
		proc.publishMu.Lock()
		projection := r.projectWindow(ctx, proc, 0)
		tail := projection.Text
		if !projection.Screened && !projection.Empty {
			tail = captureUnavailableText
		}
		if tail != "" {
			proc.safePublished = tail
		}
		proc.publishMu.Unlock()
		if tail != "" {
			r.publish(ctx, proc.ProjectID, proc.SessionID, api.BackgroundProcessEvent{
				ProcessID: proc.Handle,
				SessionID: proc.SessionID,
				Stream:    "stdout",
				Text:      tail,
				EndOffset: proc.buffer.NextCursor(),
				Running:   running,
				Reset:     true,
			})
		}
	}
	r.publishTerminal(ctx, proc)
	return refusal
}

// WatchIndex hands the process the Git index captured before it spawned. A
// process that already published its exit releases the capture at once.
func (r *ProcessLifecycle) WatchIndex(sessionID, handle string, snapshot indexwatch.Snapshot) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		snapshot.Release()
		return
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if proc.terminalPublished || proc.discarded {
		snapshot.Release()
		return
	}
	proc.resources.indexWatch.Release()
	proc.resources.indexWatch = snapshot
}

// TakeIndexWatch returns the process's index capture to an awaiting caller.
func (r *ProcessLifecycle) TakeIndexWatch(sessionID, handle string) indexwatch.Snapshot {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return indexwatch.Snapshot{}
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	snapshot := proc.resources.indexWatch
	proc.resources.indexWatch = indexwatch.Snapshot{}
	return snapshot
}

// Discard removes a finished inline await job.
func (r *ProcessLifecycle) Discard(sessionID, handle string) {
	r.jobs.remove(strings.TrimSpace(sessionID), strings.TrimSpace(handle))
}

// Stop requests process-tree termination and returns the currently observed exit state.
func (r *ProcessLifecycle) Stop(sessionID, handle string, reason TerminationReason) (*api.BackgroundProcessStopResult, error) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil {
		return nil, err
	}
	r.killProcess(proc, reason)
	r.sweeper.onJobEnded()
	running, hasExit, exitCode, settledReason, liveness := r.jobs.exitState(proc)
	out := &api.BackgroundProcessStopResult{
		ProcessID:         handle,
		StopRequested:     true,
		Running:           running,
		Liveness:          liveness,
		TerminationReason: api.BackgroundProcessTerminationReason(settledReason),
	}
	if hasExit {
		out.ExitCode = &exitCode
	}
	return out, nil
}

func (r *ProcessLifecycle) killProcess(proc *Process, reason TerminationReason) {
	if proc == nil {
		return
	}
	r.jobs.mu.Lock()
	if proc.stopClosed != nil {
		waitClosed := proc.stopClosed
		r.jobs.mu.Unlock()
		<-waitClosed
		return
	}
	if !proc.running || proc.settling || proc.stopped {
		r.jobs.mu.Unlock()
		return
	}
	if proc.timeout > 0 && !proc.startedAt.IsZero() && time.Since(proc.startedAt) >= proc.timeout {
		r.jobs.mu.Unlock()
		return
	}
	proc.stopped = true
	proc.reason = reason
	cancel := proc.cancel
	cancelCause := proc.cancelCause
	onStop := proc.onStop
	proc.onStop = nil
	var stopClosed chan struct{}
	if onStop != nil {
		stopClosed = make(chan struct{})
		proc.stopClosed = stopClosed
	}
	async := proc.async
	pty := proc.pty
	eventCtx := proc.eventCtx
	screen := proc.screen
	r.jobs.mu.Unlock()
	if stopClosed != nil {
		defer close(stopClosed)
	}
	if onStop != nil {
		onStop(reason)
	}
	if async != nil {
		async.Kill()
	}
	if pty != nil {
		r.output.closePTY(eventCtx, proc, pty)
	}
	if screen != nil {
		screen.Close()
	}
	if cancelCause != nil {
		cancelCause(WithCauseReason(context.Canceled, reason))
	}
	if cancel != nil {
		cancel()
	}
}

// DisposeAwaitedSession stops and removes unpromoted awaited commands for a
// released turn while leaving background jobs running. Like every stop of
// several jobs, it returns what their stops could not end.
func (r *ProcessLifecycle) DisposeAwaitedSession(ctx context.Context, sessionID string, reason TerminationReason) error {
	return r.settleTurnProcesses(ctx, sessionID, reason, false)
}

// StopTurnProcesses also joins promoted foreground jobs. Their visible handles
// stay available for the completion receipt and any pending watch.
func (r *ProcessLifecycle) StopTurnProcesses(ctx context.Context, sessionID string, reason TerminationReason) error {
	return r.settleTurnProcesses(ctx, sessionID, reason, true)
}

func (r *ProcessLifecycle) settleTurnProcesses(ctx context.Context, sessionID string, reason TerminationReason, stopPromoted bool) error {
	ctx, cancel := withDefaultCloseTimeout(ctx)
	defer cancel()
	if r == nil {
		return nil
	}
	if reason == "" {
		reason = TerminationReasonFromContext(ctx, TerminationStopped)
	}
	sessionID = strings.TrimSpace(sessionID)
	r.jobs.mu.Lock()
	var stopping, discard []*Process
	for _, proc := range r.jobs.sessions[sessionID] {
		if proc.silent {
			proc.discarded = true
			discard = append(discard, proc)
		} else if !stopPromoted || (proc.mode != JobModeAwaited && !proc.continued) {
			continue
		}
		if !proc.settledLocked() {
			stopping = append(stopping, proc)
		}
	}
	r.jobs.mu.Unlock()
	left := r.stopAll(ctx, stopping, reason)
	for _, proc := range discard {
		r.jobs.mu.Lock()
		settled := proc.settledLocked()
		r.jobs.mu.Unlock()
		if settled { // otherwise the wait was given up, and the next one finds it
			r.jobs.remove(sessionID, proc.Handle)
		}
	}
	return left
}

// ProgramsLeft reports whether the stop of any job of a session was incomplete. It
// still says so once the session's jobs are gone.
func (r *ProcessLifecycle) ProgramsLeft(sessionID string) bool {
	if r == nil {
		return false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	return r.jobs.leftPrograms[strings.TrimSpace(sessionID)]
}

// StopUnderRoot stops and awaits live background jobs matching handles or working in folder.
func (r *ProcessLifecycle) StopUnderRoot(
	ctx context.Context,
	projectID string,
	sessionIDs map[string]struct{},
	folder Folder,
	handles []RootProcess,
	reason TerminationReason,
) error {
	if folder.isZero() {
		return errors.New("folder required to stop commands")
	}
	if reason == "" {
		reason = TerminationReasonFromContext(ctx, TerminationRootDetached)
	}
	return r.stopCommands(ctx, projectID, sessionIDs, folder, handles, reason)
}

// StopForProjectDeletion ends commands even outside the attached folders.
// DisposeProject handles the later removal of their completion records.
func (r *ProcessLifecycle) StopForProjectDeletion(ctx context.Context, projectID string, sessionIDs map[string]struct{}) error {
	if strings.TrimSpace(projectID) == "" {
		return errors.New("project ID required to stop commands")
	}
	return r.stopCommands(ctx, projectID, sessionIDs, Folder{}, nil, TerminationProjectDeleted)
}

func (r *ProcessLifecycle) stopCommands(
	ctx context.Context, projectID string, sessionIDs map[string]struct{},
	folder Folder, handles []RootProcess, reason TerminationReason,
) error {
	ctx, cancel := withDefaultCloseTimeout(ctx)
	defer cancel()
	if r == nil || r.jobs == nil {
		return nil
	}
	projectID = strings.TrimSpace(projectID)
	seen := make(map[string]*Process)
	r.jobs.mu.Lock()
	if projectID != "" {
		r.jobs.detachingRoots[projectID] = append(r.jobs.detachingRoots[projectID], folder)
		defer func() {
			r.jobs.mu.Lock()
			roots := r.jobs.detachingRoots[projectID]
			for i, candidate := range roots {
				if candidate == folder {
					r.jobs.detachingRoots[projectID] = append(roots[:i], roots[i+1:]...)
					break
				}
			}
			if len(r.jobs.detachingRoots[projectID]) == 0 {
				delete(r.jobs.detachingRoots, projectID)
			}
			r.jobs.mu.Unlock()
		}()
	}
	for _, item := range handles {
		sid := strings.TrimSpace(item.SessionID)
		hid := strings.TrimSpace(item.Handle)
		if procs := r.jobs.sessions[sid]; procs != nil {
			if proc := procs[hid]; proc != nil && proc.running {
				seen[sid+"/"+hid] = proc
			}
		}
	}
	for sessionID, procs := range r.jobs.sessions {
		for handle, proc := range procs {
			if proc == nil || !proc.running {
				continue
			}
			if !matchesProjectOrSessions(proc, sessionID, projectID, sessionIDs) {
				continue
			}
			if !r.jobs.worksInLocked(proc, folder) {
				continue
			}
			seen[sessionID+"/"+handle] = proc
		}
	}
	r.jobs.mu.Unlock()
	return r.stopAll(ctx, slices.Collect(maps.Values(seen)), reason)
}

// stopAll stops every listed process and returns whatever any stop left running.
func (r *ProcessLifecycle) stopAll(ctx context.Context, procs []*Process, reason TerminationReason) error {
	for _, proc := range procs {
		r.killProcess(proc, reason)
	}
	var left []error
	for _, proc := range procs {
		if err := r.awaitSettled(ctx, proc); err != nil {
			return errors.Join(append(left, err)...)
		}
		r.jobs.mu.Lock()
		left = append(left, proc.stopLeft)
		r.jobs.mu.Unlock()
	}
	return errors.Join(left...)
}

// awaitSettled waits for process exit and output drain under the caller's deadline.
func (r *ProcessLifecycle) awaitSettled(ctx context.Context, proc *Process) error {
	select {
	case <-proc.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// OnExit releases process-scoped resources after exit, or immediately for an absent handle.
func (r *ProcessLifecycle) OnExit(sessionID, handle string, fn func()) {
	if r == nil || fn == nil {
		return
	}
	r.jobs.mu.Lock()
	proc := r.jobs.ownedProcessesLocked(strings.TrimSpace(sessionID))[strings.TrimSpace(handle)]
	r.jobs.mu.Unlock()
	if proc == nil {
		fn()
		return
	}
	go func() {
		<-proc.done
		fn()
	}()
}

func (r *Output) publishTerminal(ctx context.Context, proc *Process) confine.Observation {
	if r == nil || proc == nil {
		return confine.Observation{}
	}
	r.jobs.mu.Lock()
	if proc.discarded {
		// The retained physical drain owns release and closes only after it
		// finishes; terminal publication must not take that custody away.
		r.jobs.mu.Unlock()
		return confine.Observation{}
	}
	if !proc.hasExit || proc.terminalPublished || proc.silent {
		r.jobs.mu.Unlock()
		return confine.Observation{}
	}
	proc.terminalPublished = true
	endEv, emitEnd := r.jobs.finishProjectProcessLocked(proc)
	publishProject := r.publishProject
	completion := Completion{
		IsCheck:        proc.isCheck,
		SourceRevision: proc.sourceRevision, SourceRootDigest: proc.sourceRootDigest, VerificationStart: proc.verificationStart, Cwd: proc.cwd,
		Handle: proc.Handle, Attempt: proc.run.Attempt, SessionID: proc.SessionID, RootSessionID: proc.RootSessionID, ProjectID: proc.ProjectID,
		OriginTool: proc.originTool, ToolCallID: proc.toolCallID, RunID: proc.runID,
		UserIntentID: proc.userIntentID, WorkflowRunID: proc.workflowRunID,
		Mode: proc.mode, StartedAt: proc.startedAt, FinishedAt: proc.finishedAt, PersonWait: proc.personWaitedLocked(proc.finishedAt),
		TerminationReason: proc.reason, ExitCode: proc.exitCode, Failure: proc.failure,
		Stages: append([]hostcmd.StageResult(nil), proc.Stages...),
	}
	owned := proc.resources.take()
	completion.ProgramStop = owned.programStop
	completion.Feedback = owned.feedback
	completion.ProgramReceipt = proc.programReceipt
	completion.ReleaseNotices = owned.releaseNotices
	completion.IndexWatch = owned.indexWatch
	exitCode := proc.exitCode
	activity := proc.settledActivityLocked()
	confinement := proc.confinementLocked()
	originTool := proc.originTool
	sessionID := proc.SessionID
	publish := r.publish
	complete := r.complete
	r.jobs.mu.Unlock()
	body, _, screening := r.safeOutput(ctx, proc)
	completion.Tail = screenedOrSuppressed(CutTail(body, r.ringBufferBytes), screening)
	if emitEnd && publishProject != nil {
		publishProject(ctx, endEv)
	}
	r.notifyChanged(ctx, proc.SessionID, proc.Handle, true)
	stamped := confine.StampRefusal(originTool, sessionID, confinement.Boundary, confine.RefusalContext{
		MediatedNetwork:        confinement.Network(),
		RemotePackageExecution: confinement.Report.RemotePackageExecution,
		CommandLine:            hostcmd.CommandLine(completion.Stages),
		FailedStages:           hostcmd.FailedStages(completion.Stages, exitCode),
		TerminationReason:      string(completion.TerminationReason),
		Refusals:               confinement.SettledRefusals(ctx),
		GitTransports:          confinement.GitTransports(),
		Programs:               confinement.Programs(),
	})
	stamped.Observation = confinement.MergedObservation(stamped.Observation)
	completion.BoundaryRefusal = string(stamped.Attribution)
	completion.GuidanceCodes = append([]policycode.Code(nil), stamped.GuidanceCodes...)
	completion.Observation = stamped.Observation
	if publish != nil {
		proc.publishMu.Lock()
		publish(ctx, proc.ProjectID, proc.SessionID, api.BackgroundProcessEvent{
			ProcessID:         proc.Handle,
			SessionID:         proc.SessionID,
			Stream:            "exit",
			EndOffset:         proc.buffer.NextCursor(),
			Running:           false,
			ExitCode:          &exitCode,
			Activity:          activity,
			TerminationReason: api.BackgroundProcessTerminationReason(completion.TerminationReason),
		})
		proc.publishMu.Unlock()
	}
	if complete != nil {
		complete(ctx, completion)
		return completion.Observation
	}
	owned.release()
	return completion.Observation
}
