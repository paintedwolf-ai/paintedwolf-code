package sessions

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/tools"
)

type credentialJobOwner struct {
	jobSeq uint64
	callID string
	role   string
	spanID string
}

// credentialProgressRecorder receives a joined job's cumulative work; a
// foreground preparation monitor counts it as progress.
type credentialProgressRecorder interface {
	RecordCumulativeWork(jobID string, totalCompleted int64) bool
}

type credentialProgressWaiter struct {
	jobID string
	mon   credentialProgressRecorder
}

func (r *credentialRoot) joinedJobID(jobSeq uint64) string {
	if r == nil || jobSeq == 0 {
		return ""
	}
	return fmt.Sprintf("credential:%s:%s:%d:%d", r.projectID, r.id, r.trace.lifetimeID, jobSeq)
}

func (r *credentialRoot) addProgressWaiter(jobID string, mon credentialProgressRecorder) func() {
	if r == nil || mon == nil || jobID == "" {
		return func() {}
	}
	r.waiters.mu.Lock()
	r.waiters.nextID++
	id := r.waiters.nextID
	if r.waiters.entries == nil {
		r.waiters.entries = make(map[uint64]credentialProgressWaiter)
	}
	r.waiters.entries[id] = credentialProgressWaiter{jobID: jobID, mon: mon}
	r.waiters.mu.Unlock()
	return func() {
		r.waiters.mu.Lock()
		delete(r.waiters.entries, id)
		r.waiters.mu.Unlock()
	}
}

func (r *credentialRoot) notifyWorkUnit(jobSeq uint64, totalCompleted int64) {
	if r == nil || jobSeq == 0 || totalCompleted <= 0 {
		return
	}
	jobID := r.joinedJobID(jobSeq)
	r.waiters.mu.Lock()
	if len(r.waiters.entries) == 0 {
		r.waiters.mu.Unlock()
		return
	}
	targets := make([]credentialProgressWaiter, 0, len(r.waiters.entries))
	for _, w := range r.waiters.entries {
		if w.jobID == jobID {
			targets = append(targets, w)
		}
	}
	r.waiters.mu.Unlock()
	for _, w := range targets {
		w.mon.RecordCumulativeWork(jobID, totalCompleted)
	}
}

func waitModeForCall(ctx context.Context, kicked bool, owner credentialJobOwner) string {
	callerID := observability.CallIdentityFromContext(ctx).CallID
	if kicked || (callerID != "" && owner.callID == callerID) {
		return "owner"
	}
	return "waiter"
}

func callIdentityForWait(ctx context.Context, wait tools.CredentialWait) observability.CallIdentity {
	id := observability.CallIdentityFromContext(ctx)
	if wait.SessionID != "" && id.SessionID == "" {
		id.SessionID = wait.SessionID
	}
	if wait.Role != "" {
		id.Role = wait.Role
	}
	return id
}

func (i *credentialIndex) newWaitSpan(ctx context.Context, root *credentialRoot, kicked bool, owner credentialJobOwner, stepSeq uint64, joinedJobID string) *observability.PhaseSpan {
	waitMode := waitModeForCall(ctx, kicked, owner)
	phaseOwner := observability.PhaseOwner{JobSeq: owner.jobSeq, CallID: owner.callID, Role: observability.CallRole(owner.role), JoinedJob: joinedJobID}
	_, span := observability.BeginBlockingPhase(ctx, observability.PhaseCredentialWait, phaseOwner, func() []any {
		i.mu.Lock()
		curOwner := root.trace.owner
		curStep := root.trace.stepSeq
		qSize := root.pending.len() + root.credPending.len()
		i.mu.Unlock()
		return []any{
			"joined_job_id", root.joinedJobID(curOwner.jobSeq),
			"owner_job_seq", curOwner.jobSeq,
			"owner_step_seq", curStep,
			"owner_call_id", curOwner.callID,
			"owner_role", curOwner.role,
			"directories", root.directories.Load(),
			"credential_candidates", root.credentialFiles.Load(),
			"queue_size", qSize,
		}
	},
		"project_id", root.projectID,
		"root_id", root.id,
		"wait_mode", waitMode,
		"initial_owner_job_seq", owner.jobSeq,
		"initial_owner_call_id", owner.callID,
		"initial_owner_role", owner.role,
		"owner_step_seq", stepSeq,
	)
	return span
}

func endWaitSpan(span *observability.PhaseSpan, withdrawn bool, err error) {
	if span == nil {
		return
	}
	switch {
	case withdrawn:
		span.EndWithResult(observability.PhaseResultWithdrawn, nil)
	case err != nil:
		span.End(err)
	default:
		span.EndWithResult(observability.PhaseResultOK, nil)
	}
}

func (i *credentialIndex) reportWorkUnit(root *credentialRoot, delta uint64) {
	if delta == 0 || root == nil {
		return
	}
	cumulative := root.trace.jobWorkUnits.Add(delta)
	i.mu.Lock()
	jobSeq := root.trace.owner.jobSeq
	i.mu.Unlock()
	if jobSeq != 0 {
		root.notifyWorkUnit(jobSeq, clampUint64ToInt64(cumulative))
	}
}
