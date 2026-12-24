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
}

// PathRefusalReviewer may review authority for a later invocation.
type PathRefusalReviewer interface {
	ReviewPathRefusals(context.Context, PathRefusalReview)
}

func (r *ProgramRuntime) reviewPathRefusals(ctx context.Context, tc tools.ToolContext, tool, source string, obs confine.Observation) {
	if r != nil {
		reviewSettledPathRefusals(ctx, r.PathRefusals, tc, tool, source, tc.EffectActionID(), obs)
	}
}

func reviewSettledPathRefusals(ctx context.Context, reviewer PathRefusalReviewer, tc tools.ToolContext, tool, source, actionID string, obs confine.Observation) {
	if reviewer == nil || tc.Source.WorkerBranchRoot != "" {
		return
	}
	reviewer.ReviewPathRefusals(ctx, PathRefusalReview{
		SandboxWriteRootAsk: SandboxWriteRootAsk{
			SessionID: tc.Identity.SessionID, ParentSessionID: tc.Identity.ParentSessionID, ProjectID: tc.Identity.ProjectID,
			ToolCallID: tc.Identity.ToolCallID, ProjectDir: tc.ActiveRootPath(), Roots: tools.ConfineRootsForAction(tc), ToolName: tool, Command: source,
			SessionScratchRoot: tc.Host.SessionScratchDir, SessionOutputRoot: tc.Host.SessionOutputDir,
		},
		ActionID:      actionID,
		ReadDenyPaths: tools.ActionConfineInputsForContext(tc, nil).ReadDenyPaths,
		Observation:   obs,
	})
}

func (r *ProgramRuntime) reviewProgramPathRefusals(ctx context.Context, run *programRun) {
	out := run.tc.Effects.Out
	if out == nil {
		return
	}
	var observation confine.Observation
	out.WithLock(func(result *tools.ToolInvocationOut) {
		observation = result.Facts.Confine
	})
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
