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

// RefusalNotice reports unshown kernel refusals while the job continues running.
type RefusalNotice struct {
	Handle     string
	SessionID  string
	ProjectID  string
	OriginTool string
	ToolCallID string
	Mode       JobMode
	StartedAt  time.Time
	Stages     []hostcmd.StageResult
	// Observation carries every refusal known when the notice was built.
	Observation confine.Observation
	// ShownBefore records the watermark before this notice was offered.
	ShownBefore int
	// Unshown counts the refusals no earlier result showed.
	Unshown int
}

// RefusalPublisher receives refusal notices for visible running jobs and
// reports whether a wait or queue accepted the notice.
type RefusalPublisher func(ctx context.Context, notice RefusalNotice) bool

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
	if r.refused == nil || proc.refusalNotice != nil || !proc.running {
		return
	}
	proc.refusalNotice = time.AfterFunc(refusalNoticeSettle, func() { r.publishRefusals(ctx, proc) })
}

func (r *Output) publishRefusals(ctx context.Context, proc *Process) {
	r.jobs.mu.Lock()
	proc.refusalNotice = nil
	refusals := proc.confinementLocked().Refusals()
	r.jobs.mu.Unlock()
	r.publishRefusalSnapshot(ctx, proc, refusals)
}

func (r *Output) publishRefusalSnapshot(ctx context.Context, proc *Process, refusals confine.SandboxRefusals) {
	r.jobs.mu.Lock()
	// Silent foreground jobs report refusals in their tool result.
	if r.refused == nil || proc.silent || proc.discarded || !proc.running || len(refusals.Refusals) <= proc.refusalsShown {
		r.jobs.mu.Unlock()
		return
	}
	shown := len(refusals.Refusals)
	notice := RefusalNotice{
		Handle: proc.Handle, SessionID: proc.SessionID, ProjectID: proc.ProjectID,
		OriginTool: proc.originTool, ToolCallID: proc.toolCallID, Mode: proc.mode,
		StartedAt: proc.startedAt, Stages: append([]hostcmd.StageResult(nil), proc.Stages...),
		ShownBefore: proc.refusalsShown,
		Unshown:     shown - proc.refusalsShown,
	}
	confinement, publish := proc.confinementLocked(), r.refused
	r.jobs.mu.Unlock()
	notice.Observation = confine.StampRefusal(notice.OriginTool, notice.SessionID, confinement.Boundary, confine.RefusalContext{
		MediatedNetwork:        confinement.Network(),
		RemotePackageExecution: confinement.Report.RemotePackageExecution,
		Running:                true,
		Refusals:               refusals,
	}).Observation
	if !publish(ctx, notice) {
		return
	}
	r.jobs.mu.Lock()
	proc.refusalsShown = max(proc.refusalsShown, shown)
	r.jobs.mu.Unlock()
}

// NoteRefusalsShown advances the notice watermark after a tool result.
func (r *Output) NoteRefusalsShown(sessionID, handle string, shown int) {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return
	}
	r.jobs.mu.Lock()
	proc.refusalsShown = max(proc.refusalsShown, shown)
	r.jobs.mu.Unlock()
}

// UnshownRefusals counts the job's refusals no result or notice has shown.
func (r *Output) UnshownRefusals(sessionID, handle string) int {
	proc, err := r.jobs.lookup(sessionID, handle)
	if err != nil || proc == nil {
		return 0
	}
	r.jobs.mu.Lock()
	defer r.jobs.mu.Unlock()
	return max(0, len(proc.confinementLocked().Refusals().Refusals)-proc.refusalsShown)
}

// RefusalObservation returns the job's current confinement refusals and total
// refusal count for live delivery-time rendering.
func (r *Registry) RefusalObservation(sessionID, handle string) (confine.Observation, int, bool) {
	if r == nil {
		return confine.Observation{}, 0, false
	}
	r.jobs.mu.Lock()
	proc := r.jobs.sessions[strings.TrimSpace(sessionID)][strings.TrimSpace(handle)]
	if proc == nil {
		r.jobs.mu.Unlock()
		return confine.Observation{}, 0, false
	}
	originTool, procSessionID, running := proc.originTool, proc.SessionID, proc.running
	confinement := proc.confinementLocked()
	refusals := confinement.Refusals()
	r.jobs.mu.Unlock()
	obs := confine.StampRefusal(originTool, procSessionID, confinement.Boundary, confine.RefusalContext{
		MediatedNetwork:        confinement.Network(),
		RemotePackageExecution: confinement.Report.RemotePackageExecution,
		Running:                running,
		Refusals:               refusals,
	}).Observation
	return obs, len(refusals.Refusals), true
}
