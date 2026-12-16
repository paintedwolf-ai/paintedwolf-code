package command

import (
	"context"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/recall/recallargs"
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
	for _, handle := range unjoined {
		job := jobHandoff(ctx, supervisor, registrar, e.callTC, handle)
		outcome.BackgroundJobs = append(outcome.BackgroundJobs, job)
	}
}

// Watches are optional. A failed registration must not hide an unjoined job.
func jobHandoff(ctx context.Context, supervisor *ProgramSupervisor, registrar DerivedWatchRegistrar, tc tools.ToolContext, handle string) ProgramBackgroundJob {
	job := ProgramBackgroundJob{Handle: handle}
	if supervisor != nil && supervisor.Background != nil {
		job.OutputPath, _ = supervisor.Background.OutputPathForHandle(tc.Identity.SessionID, handle)
		job.ShellOutputPath = tools.ShellOutputPath(ctx, tc, job.OutputPath, "output.txt")
	}
	if registrar != nil {
		if h, ok, err := registrar.HandoffCommand(context.WithoutCancel(ctx), tc, handle, 0); err == nil && ok {
			job.WatchHandle = h.WatchHandle
			job.WaitCondition = &h.WaitCondition
			job.OutputCursor = h.OutputCursor
		}
	}
	job.NextRequest = &recall.RecordContinuation{Record: recallargs.RecordRequest{
		View:   "job.output",
		Params: map[string]any{"handle": handle, "cursor": job.OutputCursor},
	}}
	return job
}
