package command

import (
	"context"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/tools"
)

// PathRefusalReview is the host's settled observation of the finished action.
type PathRefusalReview struct {
	SandboxWriteRootAsk
	ActionID      string
	ReadDenyPaths []string
	Observation   confine.Observation
	// Await holds the caller until the review is answered. A detached program
	// settles without waiting.
	Await bool
}

// PathRefusalReviewer reviews authority for a later invocation and returns the
// answers of an awaited review.
type PathRefusalReviewer interface {
	ReviewPathRefusals(context.Context, PathRefusalReview) []confine.AccessReview
}

// awaitPathRefusalReview holds a finished foreground call until the review of
// its refused paths is answered, then puts the answers on its result.
func (r *ProgramRuntime) awaitPathRefusalReview(ctx context.Context, tc tools.ToolContext, out *tools.ToolInvocationOut, tool, source string) {
	if r == nil || out == nil {
		return
	}
	reviews := reviewSettledPathRefusals(ctx, r.PathRefusals, tc, tool, source, tc.EffectActionID(), settledConfinement(out), true)
	out.WithLock(func(result *tools.ToolInvocationOut) { result.Facts.Confine.Reviews = reviews })
}

// reviewDetachedPathRefusals opens the review for a program whose call already returned.
func (r *ProgramRuntime) reviewDetachedPathRefusals(ctx context.Context, run *programRun) {
	if out := run.tc.Effects.Out; out != nil {
		reviewSettledPathRefusals(ctx, r.PathRefusals, run.tc, run.tool, run.source, run.tc.EffectActionID(), settledConfinement(out), false)
	}
}

func settledConfinement(out *tools.ToolInvocationOut) (observation confine.Observation) {
	out.WithLock(func(result *tools.ToolInvocationOut) { observation = result.Facts.Confine })
	return observation
}

func reviewSettledPathRefusals(ctx context.Context, reviewer PathRefusalReviewer, tc tools.ToolContext, tool, source, actionID string, obs confine.Observation, await bool) []confine.AccessReview {
	if reviewer == nil || tc.Source.WorkerBranchRoot != "" {
		return nil
	}
	return reviewer.ReviewPathRefusals(ctx, PathRefusalReview{
		SandboxWriteRootAsk: SandboxWriteRootAsk{
			SessionID: tc.Identity.SessionID, ParentSessionID: tc.Identity.ParentSessionID, ProjectID: tc.Identity.ProjectID,
			ToolCallID: tc.Identity.ToolCallID, ProjectDir: tc.ActiveRootPath(), ToolName: tool, Command: source,
			SessionScratchRoot: tc.Host.SessionScratchDir, SessionOutputRoot: tc.Host.SessionOutputDir,
		},
		ActionID:      actionID,
		ReadDenyPaths: tools.ActionConfineInputsForContext(tc, nil).ReadDenyPaths,
		Observation:   obs,
		Await:         await,
	})
}

func (r *ProgramRuntime) reviewProgramPathRefusals(ctx context.Context, run *programRun) {
	if run.tc.Effects.Out == nil {
		return
	}
	var observation confine.Observation
	run.tc.Effects.Out.WithLock(func(result *tools.ToolInvocationOut) { observation = result.Facts.Confine })
	r.reviewPathRefusals(ctx, run.tc, run.tool, run.source, observation)
}

func (e *programEvaluation) observeRunningConfinement() {
	if out := e.callTC.Effects.Out; out != nil {
		e.run.tc.Effects.Out.WithLock(func(child *tools.ToolInvocationOut) {
			out.Facts.Confine = child.Facts.Confine
			out.Facts.Confine.Running = true
		})
	}
}
