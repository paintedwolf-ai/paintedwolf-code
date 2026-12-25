package bgprocess

import (
	"context"
	"errors"
	"strings"
)

// sessionDrain retains the physical jobs after their public handles disappear.
// It exists only until those exact jobs finish exiting and draining output, and
// until the session owes no more work for them or for jobs dropped earlier.
type sessionDrain struct {
	procs map[string]*Process
	// abandoned is why the work still owed is canceled; empty lets it finish.
	abandoned TerminationReason
	done      chan struct{}
}

// owedWork follows from a job or call, such as closing its records, and can outlive
// the job's handle.
type owedWork struct {
	projectID string
	cancel    context.CancelCauseFunc
	ended     chan struct{}
}

// oweLocked runs work outside r.mu. The session owes it until it ends, so that
// disposal can join it.
func (r *processTable) oweLocked(ctx context.Context, sessionID, projectID string, work func(context.Context)) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	owed := &owedWork{projectID: projectID, cancel: cancel, ended: make(chan struct{})}
	if r.owed[sessionID] == nil {
		r.owed[sessionID] = make(map[*owedWork]struct{})
	}
	r.owed[sessionID][owed] = struct{}{}
	if drain := r.drains[sessionID]; drain != nil && drain.abandoned != "" {
		cancel(WithCauseReason(context.Canceled, drain.abandoned))
	} else if r.closed {
		cancel(WithCauseReason(context.Canceled, TerminationAppQuit))
	}
	go func() {
		defer close(owed.ended)
		defer cancel(nil)
		work(ctx)
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.owed[sessionID], owed)
		if len(r.owed[sessionID]) == 0 {
			delete(r.owed, sessionID)
		}
	}()
}

// Owe runs work that a session's call leaves behind when it returns. Disposing the
// session, its project or the registry waits for it. Its context outlives ctx and is
// canceled, with the reason as its cause, when the chat or project is deleted or the
// registry closes.
func (r *ProcessLifecycle) Owe(ctx context.Context, sessionID, projectID string, work func(context.Context)) {
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	r.jobs.oweLocked(ctx, strings.TrimSpace(sessionID), strings.TrimSpace(projectID), work)
}

// noticeForgottenLocked reports a dropped job.
func (r *processTable) noticeForgottenLocked(proc *Process) {
	if notice := r.onHandleEvicted; notice != nil {
		r.oweLocked(context.Background(), proc.SessionID, proc.ProjectID, func(context.Context) { notice(proc.SessionID, proc.Handle) })
	}
}

func (r *processTable) owesProjectLocked(sessionID, projectID string) bool {
	for owed := range r.owed[sessionID] {
		if owed.projectID == projectID {
			return true
		}
	}
	return false
}

func (r *processTable) drainInProjectLocked(sessionID, projectID string) bool {
	for _, proc := range r.drains[sessionID].procs {
		if proc.ProjectID == projectID {
			return true
		}
	}
	return r.owesProjectLocked(sessionID, projectID)
}

// abandonOwedLocked cancels what a draining session still owes, now and later.
func (r *processTable) abandonOwedLocked(sessionID string, reason TerminationReason) {
	drain := r.drains[sessionID]
	if drain == nil || !reason.EndsOwner() {
		return
	}
	drain.abandoned = reason
	for owed := range r.owed[sessionID] {
		owed.cancel(WithCauseReason(context.Canceled, reason))
	}
}

func (r *processTable) beginDrainLocked(sessionID string) *sessionDrain {
	if drain := r.drains[sessionID]; drain != nil {
		return drain
	}
	procs := r.sessions[sessionID]
	delete(r.sessions, sessionID)
	if len(procs) == 0 && len(r.owed[sessionID]) == 0 {
		return nil
	}
	for handle, proc := range procs {
		r.unindexProjectProcessLocked(proc)
		delete(r.workDirs, handle)
		proc.discarded = true
		r.noticeForgottenLocked(proc)
	}
	drain := &sessionDrain{procs: procs, done: make(chan struct{})}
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
	r.mu.Lock()
	owned := make([]completionResources, 0, len(drain.procs))
	for _, proc := range drain.procs {
		owned = append(owned, proc.resources.take())
	}
	r.mu.Unlock()
	for _, resources := range owned {
		resources.release()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for len(r.owed[sessionID]) > 0 {
		for owed := range r.owed[sessionID] {
			r.mu.Unlock()
			<-owed.ended
			r.mu.Lock()
			break
		}
	}
	if r.drains[sessionID] == drain {
		delete(r.drains, sessionID)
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
	select {
	case <-proc.done:
		return false
	default:
		return true
	}
}

// DisposeSession hides handles, closes admission and joins their physical drain.
// A canceled wait leaves the same drain owned for retry until every job settles.
func (r *ProcessLifecycle) DisposeSession(ctx context.Context, sessionID string, reason TerminationReason) error {
	if r == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if reason == "" {
		reason = TerminationReasonFromContext(ctx, TerminationChatDeleted)
	}
	r.jobs.mu.Lock()
	drain := r.jobs.beginDrainLocked(sessionID) //nolint:contextcheck // eviction notices run under table lifetime
	r.jobs.abandonOwedLocked(sessionID, reason)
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
		r.jobs.beginDrainLocked(sessionID) //nolint:contextcheck // eviction notices run under table lifetime
	}
	for sessionID := range r.jobs.owed {
		r.jobs.beginDrainLocked(sessionID) //nolint:contextcheck // eviction notices run under table lifetime
	}
	drains := make([]*sessionDrain, 0, len(r.jobs.drains))
	for sessionID, drain := range r.jobs.drains {
		r.jobs.abandonOwedLocked(sessionID, TerminationAppQuit)
		drains = append(drains, drain)
	}
	r.jobs.mu.Unlock()
	r.sweeper.close()
	return r.settleDrains(ctx, drains, TerminationAppQuit)
}

func (r *ProcessLifecycle) settleDrains(ctx context.Context, drains []*sessionDrain, reason TerminationReason) error {
	for _, drain := range drains {
		for _, proc := range drain.procs {
			r.killProcess(proc, reason)
		}
	}
	for _, drain := range drains {
		select {
		case <-drain.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// failStart settles an admitted job that never acquired a child. A concurrent
// teardown may already have hidden it, so it still owes physical completion.
func (r *processTable) failStart(proc *Process, cause error) error {
	r.mu.Lock()
	reason := proc.reason
	proc.running, proc.hasExit, proc.exitCode = false, true, -1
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
