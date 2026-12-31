package command

import (
	"context"
	"log/slog"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/toolreach"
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

// handoffBackgroundJobs names the jobs the program did not wait for. With watched
// set, each has the watch that tells of its end. A job whose watch cannot be
// registered is still named.
func handoffBackgroundJobs(ctx context.Context, supervisor *ProgramSupervisor, registrar DerivedWatchRegistrar, e *programEvaluation, watched bool) []ProgramBackgroundJob {
	if e == nil || supervisor == nil || registrar == nil {
		return nil
	}
	jobs := supervisor.Jobs(e.callTC.Identity.SessionID, e.callTC.Identity.ProjectID)
	var handoffs []ProgramBackgroundJob
	for _, handle := range jobs.UnjoinedFromCall(e.ctx) { //nolint:contextcheck // Identifies the evaluated call's bare-wait set.
		if !watched {
			handoffs = append(handoffs, ProgramBackgroundJob{Handle: handle})
			continue
		}
		h, ok, err := registrar.HandoffCommand(context.WithoutCancel(ctx), e.callTC, handle, 0)
		if err != nil || !ok {
			slog.WarnContext(ctx, "a background job is named without a watch", "handle", handle, "error", err)
			handoffs = append(handoffs, ProgramBackgroundJob{Handle: handle})
			continue
		}
		job := backgroundJob(handle, h)
		job.NextCalls = jobControls(ctx, supervisor, e.callTC, handle)
		handoffs = append(handoffs, job)
	}
	return handoffs
}

// reserveBackgroundJobs is the widest background_jobs handoffBackgroundJobs
// can state for the call's unjoined jobs, for the receipt fit.
func reserveBackgroundJobs(ctx context.Context, supervisor *ProgramSupervisor, registrar DerivedWatchRegistrar, e *programEvaluation) []ProgramBackgroundJob {
	if e == nil || supervisor == nil || registrar == nil {
		return nil
	}
	var reserved []ProgramBackgroundJob
	for _, handle := range supervisor.Jobs(e.callTC.Identity.SessionID, e.callTC.Identity.ProjectID).UnjoinedFromCall(e.ctx) {
		job := backgroundJob(handle, registrar.HandoffBound(handle, 0))
		job.NextCalls = jobControls(ctx, supervisor, e.callTC, handle)
		reserved = append(reserved, job)
	}
	return reserved
}

func backgroundJob(handle string, h DerivedCommandHandoff) ProgramBackgroundJob {
	wc := h.WaitCondition
	return ProgramBackgroundJob{Handle: handle, WatchHandle: h.WatchHandle, WaitCondition: &wc, OutputCursor: h.OutputCursor}
}

func jobControls(ctx context.Context, supervisor *ProgramSupervisor, tc tools.ToolContext, handle string) []toolreach.Call {
	known, running := supervisor.Background.State(tc.Identity.SessionID, handle)
	if !known {
		return nil
	}
	reach := tools.TurnReach(tc)
	var calls []toolreach.Call
	for _, program := range []string{"wait", "kill"} {
		if program == "kill" && !running {
			continue
		}
		if reach.ProgramInvocation(ctx, program, handle) {
			calls = append(calls, toolreach.ProgramCall(program, handle))
		}
	}
	return calls
}
