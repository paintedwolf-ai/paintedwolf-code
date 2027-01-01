package bgprocess

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
)

// failureWatermark is how many failures of refused programs the model was told
// of. Only advance writes it so no other path can drift from delivered text.
type failureWatermark struct{ told int }

func (w *failureWatermark) advance(told int) { w.told = max(w.told, told) }

// RefusalNotice identifies a visible running job that went on after the sandbox
// refused one of its programs something and that program failed. What it says is
// read live at delivery.
type RefusalNotice struct {
	Handle     string
	SessionID  string
	ProjectID  string
	OriginTool string
	ToolCallID string
	Mode       JobMode
	Stages     []hostcmd.StageResult
}

// RefusalPublisher receives refusal notices for visible running jobs.
type RefusalPublisher func(ctx context.Context, notice RefusalNotice)

// ProgramWentOn records that a program job started or awaits something after a
// refused program of it failed, so that failure did not end the command, and
// offers a notice of it. A failure that does end the command is in its end.
func (r *Registry) ProgramWentOn(ctx context.Context, sessionID, handle string) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	before := proc.program.passed
	proc.program.passed, proc.noticeCtx = proc.program.refused.Failed.Count(), ctx
	more := proc.program.passed > before
	r.jobs.mu.Unlock()
	if more {
		// A query may wait for the number of refusals.
		r.Output.notifyChanged(ctx, sessionID, handle, true)
	}
	r.Output.offerRefusals(ctx, proc)
}

// untoldFailuresLocked counts the failures a visible running job went on after
// that no delivered result or notice told of.
func (proc *Process) untoldFailuresLocked() int {
	// A silent foreground job reports them in its call's result.
	if proc.silent || proc.discarded || !proc.running {
		return 0
	}
	return max(0, proc.program.passed-proc.failuresTold.told)
}

func (r *Output) offerRefusals(ctx context.Context, proc *Process) {
	r.jobs.mu.Lock()
	publish := r.refused
	if publish == nil || proc.untoldFailuresLocked() == 0 {
		r.jobs.mu.Unlock()
		return
	}
	notice := refusalNoticeLocked(proc)
	r.jobs.mu.Unlock()
	publish(ctx, notice)
}

func refusalNoticeLocked(proc *Process) RefusalNotice {
	return RefusalNotice{
		Handle: proc.Handle, SessionID: proc.SessionID, ProjectID: proc.ProjectID,
		OriginTool: proc.originTool, ToolCallID: proc.toolCallID, Mode: proc.mode,
		Stages: append([]hostcmd.StageResult(nil), proc.Stages...),
	}
}

// UntoldRefusalNotice is the notice a job would send now, if it has one.
func (r *Registry) UntoldRefusalNotice(sessionID, handle string) (RefusalNotice, bool) {
	if r == nil {
		return RefusalNotice{}, false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	if proc == nil || proc.untoldFailuresLocked() == 0 {
		return RefusalNotice{}, false
	}
	return refusalNoticeLocked(proc), true
}

// NoteFailuresTold records that a delivered result or notice told of this many
// failures of the job's refused programs. It offers a notice of any that came
// while that one was on its way.
func (r *Output) NoteFailuresTold(sessionID, handle string, told int) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	proc.failuresTold.advance(told)
	ctx := proc.noticeCtx
	r.jobs.mu.Unlock()
	if ctx != nil {
		r.offerRefusals(ctx, proc)
	}
}

// RefusalObservation is what the sandbox has refused a job while it runs.
// failures counts those of its refused programs that it tells of, and untold
// how many of them nothing has told of. An ended job has none here: its end
// reports them.
func (r *Registry) RefusalObservation(sessionID, handle string) (obs confine.Observation, failures, untold int, ok bool) {
	if r == nil {
		return confine.Observation{}, 0, 0, false
	}
	r.jobs.mu.Lock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	if proc == nil || !proc.running {
		r.jobs.mu.Unlock()
		return confine.Observation{}, 0, 0, false
	}
	originTool, procSessionID := proc.originTool, proc.SessionID
	confinement := proc.confinementLocked()
	failures, untold = proc.program.refused.Failed.Count(), proc.untoldFailuresLocked()
	r.jobs.mu.Unlock()
	return confine.StampRefusal(originTool, procSessionID, confinement.Boundary, confine.RefusalContext{
		MediatedNetwork:        confinement.Network(),
		RemotePackageExecution: confinement.Report.RemotePackageExecution,
		Running:                true,
		RunningHandle:          proc.Handle,
		Refusals:               confinement.Refusals(),
		Programs:               confinement.Programs(),
	}).Observation, failures, untold, true
}
