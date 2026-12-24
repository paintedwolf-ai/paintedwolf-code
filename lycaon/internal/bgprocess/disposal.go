package bgprocess

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
)

// sessionDrain retains the physical jobs after their public handles disappear.
// It exists only until those exact jobs finish exiting and draining output.
type sessionDrain struct {
	procs map[string]*Process
	// forgotten holds the ends of the hand-overs that forgetLocked started.
	forgotten []<-chan struct{}
	done      chan struct{}
}

// forgetLocked drops a finished job and hands over its files outside r.mu. The
// session keeps the hand-over until it ends, so that disposal can join it.
func (r *processTable) forgetLocked(proc *Process) {
	delete(r.sessions[proc.SessionID], proc.Handle)
	r.cleanupHandleAuxLocked(proc.SessionID, proc.ProjectID, proc.Handle)
	proc.liveOut.closed.Store(true)
	ended := make(chan struct{})
	if r.forgetting[proc.SessionID] == nil {
		r.forgetting[proc.SessionID] = make(map[*Process]<-chan struct{})
	}
	r.forgetting[proc.SessionID][proc] = ended
	go func() {
		defer close(ended)
		proc.liveOut.stop()
		r.onLiveFilesReleased(proc)
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.forgetting[proc.SessionID], proc)
		if len(r.forgetting[proc.SessionID]) == 0 {
			delete(r.forgetting, proc.SessionID)
		}
	}()
}

func (r *processTable) beginDrainLocked(sessionID string) *sessionDrain {
	if drain := r.drains[sessionID]; drain != nil {
		return drain
	}
	procs := r.sessions[sessionID]
	delete(r.sessions, sessionID)
	forgotten := slices.Collect(maps.Values(r.forgetting[sessionID]))
	if len(procs) == 0 && len(forgotten) == 0 {
		return nil
	}
	for handle, proc := range procs {
		r.unindexProjectProcessLocked(proc)
		delete(r.workDirs, handle)
		proc.discarded = true
		proc.liveOut.closed.Store(true)
		if fn := r.onHandleEvicted; fn != nil {
			go fn(sessionID, handle)
		}
	}
	drain := &sessionDrain{procs: procs, forgotten: forgotten, done: make(chan struct{})}
	if r.drains == nil {
		r.drains = make(map[string]*sessionDrain)
	}
	r.drains[sessionID] = drain
	go r.finishDrain(sessionID, drain)
	return drain
}

func (r *processTable) finishDrain(sessionID string, drain *sessionDrain) {
	for _, ended := range drain.forgotten {
		<-ended
	}
	for _, proc := range drain.procs {
		<-proc.done
	}
	// Join live-output shutdown and hand over its files outside r.mu
	// BEFORE deleting the drain entry or closing drain.done.
	for _, proc := range drain.procs {
		proc.liveOut.stop()
		r.onLiveFilesReleased(proc)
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
	r.jobs.mu.Lock()
	drain := r.jobs.beginDrainLocked(strings.TrimSpace(sessionID))
	r.jobs.mu.Unlock()
	if drain == nil {
		return nil
	}
	if reason == "" {
		reason = TerminationReasonFromContext(ctx, TerminationChatDeleted)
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
		r.jobs.beginDrainLocked(sessionID)
	}
	for sessionID := range r.jobs.forgetting {
		r.jobs.beginDrainLocked(sessionID)
	}
	drains := make([]*sessionDrain, 0, len(r.jobs.drains))
	for _, drain := range r.jobs.drains {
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
