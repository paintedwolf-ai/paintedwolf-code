package command

import (
	"context"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/tools"
)

// DerivedCommandHandoff carries the derived one-shot watch registration for an unjoined job or continued program.
type DerivedCommandHandoff struct {
	Handle        string
	WatchHandle   string
	WaitCondition awaitstore.Condition
	OutputCursor  int64
}

// DerivedWatchRegistrar registers derived command observations and reconciles shell joins.
type DerivedWatchRegistrar interface {
	HandoffCommand(ctx context.Context, tc tools.ToolContext, commandHandle string, outputCursor int64) (DerivedCommandHandoff, bool, error)
	// HandoffBound is the widest handoff HandoffCommand can return.
	HandoffBound(commandHandle string, outputCursor int64) DerivedCommandHandoff
	ReconcileShellJoin(ctx context.Context, tc tools.ToolContext, commandHandle string) error
}

// SetDerivedWatches wires derived watch handoff and shell join reconciliation onto the runtime and supervisor.
func (r *ProgramRuntime) SetDerivedWatches(registrar DerivedWatchRegistrar) {
	if r == nil {
		return
	}
	r.DerivedWatches = registrar
	if r.Supervisor != nil {
		r.Supervisor.SetDerivedWatches(registrar)
	}
}

func handoffBackgroundJobs(ctx context.Context, supervisor *ProgramSupervisor, registrar DerivedWatchRegistrar, e *programEvaluation, outcome *ProgramOutcome) {
	if e == nil || outcome == nil || supervisor == nil {
		return
	}
	jobs := supervisor.Jobs(e.callTC.Identity.SessionID, e.callTC.Identity.ProjectID)
	unjoined := jobs.UnjoinedFromCall(e.ctx) //nolint:contextcheck // Identifies the evaluated call's bare-wait set.
	if len(unjoined) == 0 || registrar == nil {
		return
	}
	handoffs := make([]ProgramBackgroundJob, 0, len(unjoined))
	for _, handle := range unjoined {
		h, ok, err := registrar.HandoffCommand(context.WithoutCancel(ctx), e.callTC, handle, 0)
		if err != nil || !ok {
			continue
		}
		handoffs = append(handoffs, backgroundJob(handle, h))
	}
	if len(handoffs) > 0 {
		outcome.BackgroundJobs = handoffs
	}
}

// reserveBackgroundJobs is the widest background_jobs handoffBackgroundJobs
// can state for the call's unjoined jobs, for the receipt fit.
func reserveBackgroundJobs(supervisor *ProgramSupervisor, registrar DerivedWatchRegistrar, e *programEvaluation) []ProgramBackgroundJob {
	if e == nil || supervisor == nil || registrar == nil {
		return nil
	}
	var reserved []ProgramBackgroundJob
	for _, handle := range supervisor.Jobs(e.callTC.Identity.SessionID, e.callTC.Identity.ProjectID).UnjoinedFromCall(e.ctx) {
		reserved = append(reserved, backgroundJob(handle, registrar.HandoffBound(handle, 0)))
	}
	return reserved
}

func backgroundJob(handle string, h DerivedCommandHandoff) ProgramBackgroundJob {
	wc := h.WaitCondition
	return ProgramBackgroundJob{Handle: handle, WatchHandle: h.WatchHandle, WaitCondition: &wc, OutputCursor: h.OutputCursor}
}
