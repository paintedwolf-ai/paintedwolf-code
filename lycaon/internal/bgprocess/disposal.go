package bgprocess

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"strings"
)

// sessionDrain retains the physical jobs after their public handles disappear.
// It exists only until those exact jobs finish exiting and draining output.
type sessionDrain struct {
	procs map[string]*Process
	// forgetting holds the notices about dropped jobs that were under way or that this drain started.
	forgetting     map[*Process]<-chan struct{}
	forgetSequence bool
	done           chan struct{}
}

func deletesSessionSequence(reason TerminationReason) bool {
	return reason == TerminationChatDeleted || reason == TerminationProjectDeleted
}

func (d *sessionDrain) inProject(projectID string) bool {
	for _, proc := range d.procs {
		if proc.ProjectID == projectID {
			return true
		}
	}
	return anyInProject(d.forgetting, projectID)
}

func anyInProject(forgetting map[*Process]<-chan struct{}, projectID string) bool {
	for proc := range forgetting {
		if proc.ProjectID == projectID {
			return true
		}
	}
	return false
}

// noticeForgottenLocked reports a dropped job outside r.mu. The session keeps the
// notice until it ends, so that disposal can join it.
func (r *processTable) noticeForgottenLocked(proc *Process) {
	notice := r.onHandleEvicted
	if notice == nil {
		return
	}
	ended := make(chan struct{})
	if r.forgetting[proc.SessionID] == nil {
		r.forgetting[proc.SessionID] = make(map[*Process]<-chan struct{})
	}
	r.forgetting[proc.SessionID][proc] = ended
	go func() {
		defer close(ended)
		notice(proc.SessionID, proc.Handle)
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.forgetting[proc.SessionID], proc)
		if len(r.forgetting[proc.SessionID]) == 0 {
			delete(r.forgetting, proc.SessionID)
		}
	}()
}

func (r *processTable) beginDrainLocked(sessionID string, forgetSequence bool) *sessionDrain {
	if drain := r.drains[sessionID]; drain != nil {
		if forgetSequence {
			drain.forgetSequence = true
		}
		return drain
	}
	procs := r.sessions[sessionID]
	delete(r.sessions, sessionID)
	if len(procs) == 0 && len(r.forgetting[sessionID]) == 0 {
		return nil
	}
	for handle, proc := range procs {
		r.unindexProjectProcessLocked(proc)
		delete(r.workDirs, handle)
		proc.discarded = true
		r.noticeForgottenLocked(proc)
	}
	drain := &sessionDrain{procs: procs, forgetting: maps.Clone(r.forgetting[sessionID]), forgetSequence: forgetSequence, done: make(chan struct{})}
	if r.drains == nil {
		r.drains = make(map[string]*sessionDrain)
	}
	r.drains[sessionID] = drain
	go r.finishDrain(sessionID, drain)
	return drain
}

func (r *processTable) finishDrain(sessionID string, drain *sessionDrain) {
	for _, proc := range drain.procs {
		<-proc.done
	}
	for handle, proc := range drain.procs {
		if proc.buffer != nil {
			proc.buffer.forget(handle)
		}
	}
	r.mu.Lock()
	owned := make([]completionResources, 0, len(drain.procs))
	for _, proc := range drain.procs {
		if proc.stopLeft != nil {
			slog.Warn("a job of a session that is gone left programs running", "session_id", sessionID, "handle", proc.Handle, "err", proc.stopLeft)
		}
		owned = append(owned, proc.resources.take())
	}
	r.mu.Unlock()
	for _, resources := range owned {
		resources.release()
	}
	for _, ended := range drain.forgetting {
		<-ended
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drains[sessionID] == drain {
		delete(r.drains, sessionID)
		if drain.forgetSequence {
			delete(r.sequences, sessionID)
		}
	}
	close(drain.done)
}

// ownedProcessesLocked includes hidden jobs still holding their physical lifetime.
// Admission prevents a new public session map while its prior drain is pending.
func (r *processTable) ownedProcessesLocked(sessionID string) map[string]*Process {
	if drain := r.drains[sessionID]; drain != nil {
		return drain.procs
	}
	return r.sessions[sessionID]
}

func (proc *Process) pendingDrainLocked() bool {
	if !proc.discarded {
		return false
	}
	return !proc.settledLocked()
}

// DisposeSession releases a deleted chat's output after its physical drain.
// A stop for a living chat retains the sequence and the forgotten positions.
// It returns what the jobs' stops could not end, once: the jobs are gone then.
func (r *ProcessLifecycle) DisposeSession(ctx context.Context, sessionID string, reason TerminationReason) error {
	if reason == "" {
		reason = TerminationReasonFromContext(ctx, TerminationChatDeleted)
	}
	return r.drainSession(ctx, sessionID, reason, deletesSessionSequence(reason))
}

// DrainSession stops runtime work without assuming a pending deletion commits.
// A canceled wait leaves the same drain owned for retry until every job settles.
func (r *ProcessLifecycle) DrainSession(ctx context.Context, sessionID string, reason TerminationReason) error {
	return r.drainSession(ctx, sessionID, reason, false)
}

// withDefaultCloseTimeout bounds shutdown when the caller supplied no deadline,
// while preserving any caller-supplied deadline (including a longer one).
func withDefaultCloseTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, processCloseTimeout)
}

func (r *ProcessLifecycle) drainSession(ctx context.Context, sessionID string, reason TerminationReason, forgetSeq bool) error {
	ctx, cancel := withDefaultCloseTimeout(ctx)
	defer cancel()
	if r == nil {
		return nil
	}
	trimmed := strings.TrimSpace(sessionID)
	r.jobs.mu.Lock()
	drain := r.jobs.beginDrainLocked(trimmed, forgetSeq)
	if drain == nil && forgetSeq {
		delete(r.jobs.sequences, trimmed)
	}
	r.jobs.mu.Unlock()
	if drain == nil {
		return nil
	}
	err := r.settleDrains(ctx, []*sessionDrain{drain}, reason)
	r.sweeper.onJobEnded()
	return err
}

// Close permanently closes admission; every retry joins any remaining drains.
func (r *ProcessLifecycle) Close(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, processCloseTimeout)
	defer cancel()
	if r == nil {
		return nil
	}
	r.jobs.mu.Lock()
	r.jobs.closed = true
	for sessionID := range r.jobs.sessions {
		r.jobs.beginDrainLocked(sessionID, true)
	}
	for sessionID := range r.jobs.forgetting {
		r.jobs.beginDrainLocked(sessionID, true)
	}
	drains := make([]*sessionDrain, 0, len(r.jobs.drains))
	for _, drain := range r.jobs.drains {
		drains = append(drains, drain)
	}
	r.jobs.mu.Unlock()
	r.sweeper.close()
	err := r.settleDrains(ctx, drains, TerminationAppQuit)
	return errors.Join(err, r.output.runs.WriteOwed(ctx))
}

func (r *ProcessLifecycle) settleDrains(ctx context.Context, drains []*sessionDrain, reason TerminationReason) error {
	var stopping []*Process
	r.jobs.mu.Lock()
	for _, drain := range drains {
		for _, proc := range drain.procs {
			if !proc.settledLocked() {
				stopping = append(stopping, proc)
			}
		}
	}
	r.jobs.mu.Unlock()
	left := r.stopAll(ctx, stopping, reason)
	for _, drain := range drains {
		select {
		case <-drain.done:
		case <-ctx.Done():
			return errors.Join(left, ctx.Err())
		}
	}
	return left
}

// failStart settles an admitted job that never acquired a child. A concurrent
// teardown may already have hidden it, so it still owes physical completion.
func (r *processTable) failStart(proc *Process, cause error) error {
	r.mu.Lock()
	reason := proc.reason
	proc.running, proc.hasExit, proc.exitCode = false, true, -1
	r.noteStopLocked(proc, cause)
	close(proc.done)
	r.mu.Unlock()
	if proc.screen != nil {
		proc.screen.Close()
	}
	r.remove(proc.SessionID, proc.Handle)
	switch reason {
	case TerminationAppQuit:
		return errors.Join(ErrRegistryClosed, cause)
	case TerminationChatDeleted, TerminationProjectDeleted, TerminationRootDetached,
		TerminationWorkerCompleted, TerminationWorkerCancelled:
		return errors.Join(ErrTeardownInProgress, cause)
	default:
		return cause
	}
}
