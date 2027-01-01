package command

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
)

// DerivedWatchRegistrar watches for the end of a job no one waited for.
type DerivedWatchRegistrar interface {
	WatchCommand(ctx context.Context, tc tools.ToolContext, commandHandle string) error
}

// SetDerivedWatches wires derived watch handoff onto the runtime.
func (r *ProgramRuntime) SetDerivedWatches(registrar DerivedWatchRegistrar) {
	if r == nil {
		return
	}
	r.DerivedWatches = registrar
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
		if err := registrar.WatchCommand(context.WithoutCancel(ctx), e.callTC, handle); err != nil {
			slog.WarnContext(ctx, "a background job is named without a watch", "handle", handle, "error", err)
			handoffs = append(handoffs, ProgramBackgroundJob{Handle: handle})
			continue
		}
		job := ProgramBackgroundJob{Handle: handle}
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
	for _, handle := range supervisor.Jobs(e.callTC.Identity.SessionID, e.callTC.Identity.ProjectID).UnjoinedFromCall(e.ctx) { //nolint:contextcheck // Identifies the evaluated call's bare-wait set.
		job := ProgramBackgroundJob{Handle: handle}
		job.NextCalls = jobControls(ctx, supervisor, e.callTC, handle)
		reserved = append(reserved, job)
	}
	return reserved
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
