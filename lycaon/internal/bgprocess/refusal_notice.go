package bgprocess

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
)

// refusalNoticeSettle gathers one burst of refusals into one notice.
const refusalNoticeSettle = 250 * time.Millisecond

// refusalWatermark records the highest refusal count delivered to the model.
// Only advance writes it so no other path can drift from delivered text.
type refusalWatermark struct{ shown int }

func (w *refusalWatermark) advance(shown int) {
	if shown > w.shown {
		w.shown = shown
	}
}

func (w refusalWatermark) count() int { return w.shown }

// RefusalNotice identifies a visible running job with unshown kernel refusals.
// State and refusal details are read live at delivery time.
type RefusalNotice struct {
	Handle     string
	SessionID  string
	ProjectID  string
	OriginTool string
	ToolCallID string
	Mode       JobMode
	StartedAt  time.Time
	Stages     []hostcmd.StageResult
}

// RefusalPublisher receives refusal notices for visible running jobs.
type RefusalPublisher func(ctx context.Context, notice RefusalNotice)

func (r *Output) watchRefusals(ctx context.Context, proc *Process) {
	proc.facts.Action.OnRefusal(func() { r.refusalObserved(ctx, proc) })
	// Refusals can arrive before listener registration.
	if len(proc.facts.Refusals().Refusals) > 0 {
		r.refusalObserved(ctx, proc)
	}
}

func (r *Output) refusalObserved(ctx context.Context, proc *Process) {
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	if ctx != nil {
		proc.refusalCtx = ctx
	}
	if r.refused == nil || proc.refusalNotice != nil || !proc.running {
		return
	}
	proc.refusalNotice = time.AfterFunc(refusalNoticeSettle, func() { r.publishRefusals(ctx, proc) })
}

func (r *Output) publishRefusals(ctx context.Context, proc *Process) {
	r.jobs.mu.Lock()
	proc.refusalNotice = nil
	r.jobs.mu.Unlock()
	r.offerRefusals(ctx, proc)
}

func (r *Output) offerRefusals(ctx context.Context, proc *Process) {
	r.jobs.mu.Lock()
	// Silent foreground jobs report refusals in their tool result.
	if r.refused == nil || proc.silent || proc.discarded || !proc.running ||
		len(proc.confinementLocked().Refusals().Refusals) <= proc.refusals.count() {
		r.jobs.mu.Unlock()
		return
	}
	notice := refusalNoticeLocked(proc)
	publish := r.refused
	r.jobs.mu.Unlock()
	publish(ctx, notice)
}

func refusalNoticeLocked(proc *Process) RefusalNotice {
	return RefusalNotice{
		Handle: proc.Handle, SessionID: proc.SessionID, ProjectID: proc.ProjectID,
		OriginTool: proc.originTool, ToolCallID: proc.toolCallID, Mode: proc.mode,
		StartedAt: proc.startedAt, Stages: append([]hostcmd.StageResult(nil), proc.Stages...),
	}
}

// UnshownRefusalNotice builds a refusal notice for a visible running job that
// currently has unshown refusals.
func (r *Registry) UnshownRefusalNotice(sessionID, handle string) (RefusalNotice, bool) {
	if r == nil {
		return RefusalNotice{}, false
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	if proc == nil || proc.silent || proc.discarded || !proc.running {
		return RefusalNotice{}, false
	}
	if len(proc.confinementLocked().Refusals().Refusals) <= proc.refusals.count() {
		return RefusalNotice{}, false
	}
	return refusalNoticeLocked(proc), true
}

// NoteRefusalsShown advances the delivery watermark after a tool result.
func (r *Output) NoteRefusalsShown(sessionID, handle string, shown int) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	proc.refusals.advance(shown)
	r.jobs.mu.Unlock()
}

// ConfirmRefusalsDelivered records that a refusal report containing shown
// refusals reached the model. If the running job already accumulated more
// refusals than that report held, it immediately offers a notice for the rest.
func (r *Output) ConfirmRefusalsDelivered(sessionID, handle string, shown int) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	proc.refusals.advance(shown)
	hasMore := r.refused != nil && proc.running && !proc.silent && !proc.discarded &&
		len(proc.confinementLocked().Refusals().Refusals) > proc.refusals.count()
	ctx := proc.refusalCtx
	r.jobs.mu.Unlock()
	if hasMore {
		if ctx == nil {
			ctx = context.Background()
		}
		r.offerRefusals(ctx, proc)
	}
}

// UnshownRefusals counts the job's refusals no delivered result or notice has shown.
func (r *Output) UnshownRefusals(sessionID, handle string) int {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return 0
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	return max(0, len(proc.confinementLocked().Refusals().Refusals)-proc.refusals.count())
}

func stampRefusalObservation(originTool, sessionID, handle string, running bool, confinement JobConfinement, refusals confine.SandboxRefusals) confine.Observation {
	return confine.StampRefusal(originTool, sessionID, confinement.Boundary, confine.RefusalContext{
		MediatedNetwork:        confinement.Network(),
		RemotePackageExecution: confinement.Report.RemotePackageExecution,
		Running:                running,
		RunningHandle:          handle,
		Refusals:               refusals,
	}).Observation
}

// RefusalObservation returns the job's current confinement refusals, total
// refusal count, and unshown refusal count for live delivery-time rendering.
func (r *Registry) RefusalObservation(sessionID, handle string) (obs confine.Observation, total, unshown int, ok bool) {
	if r == nil {
		return confine.Observation{}, 0, 0, false
	}
	r.jobs.mu.Lock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	if proc == nil {
		r.jobs.mu.Unlock()
		return confine.Observation{}, 0, 0, false
	}
	originTool, procSessionID, running := proc.originTool, proc.SessionID, proc.running
	confinement := proc.confinementLocked()
	refusals := confinement.Refusals()
	shown := proc.refusals.count()
	r.jobs.mu.Unlock()
	total = len(refusals.Refusals)
	unshown = max(0, total-shown)
	return stampRefusalObservation(originTool, procSessionID, proc.Handle, running, confinement, refusals), total, unshown, true
}
