package command

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func settleParked(r *ProgramRuntime, ctx context.Context, run *programRun, ending *programEnding, parked tools.ParkedProgram) {
	r.recordDetachedSettlement(ctx, run, ending)
	content, err := ending.content()
	if err == nil {
		content = r.renderParkedResult(ctx, run, content, guidance.ToolResultFacts{})
	}
	// A job that goes on from the program has taken over its fires.
	if !ending.continued.Load() {
		parked.HoldUntilTold(func() { tools.ReleaseFires(ending.fires) })
	}
	parked.Settle(ctx, content, ending.shownEnds(run), err)
}

func (r *ProgramRuntime) renderParkedResult(ctx context.Context, run *programRun, content string, extra guidance.ToolResultFacts) string {
	if r.PostTool == nil || r.Sessions == nil || run.tc.Effects.Out == nil {
		return content
	}
	sess, err := r.Sessions.Get(ctx, run.tc.Identity.SessionID)
	if err != nil || sess == nil {
		return content
	}
	var facts guidance.ToolResultFacts
	run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		facts = out.Facts
		if extra.Confine.Applied {
			facts.Confine = facts.Confine.WithoutStageReports()
		}
		facts = facts.Merge(extra)
	})
	return r.PostTool(ctx, sess, run.tool, run.envelope, content, 0, facts)
}

// promoteParked continues a program as a job and ends its wait, so that the agent
// learns of a refused program that failed while the command goes on.
func (r *ProgramRuntime) promoteParked(ctx context.Context, e *programEvaluation, ending *programEnding, parked tools.ParkedProgram) {
	err := parked.Promote(ctx, func() (tools.PromotedProgram, error) {
		select {
		case <-ending.done:
			return tools.PromotedProgram{}, tools.ErrWaitEnded
		default:
		}
		delivery := make(chan bool, 1)
		published := func(won bool) { delivery <- won }
		handle, stamped, err := r.startProgramJob(ctx, e, ending, e.call.started, delivery)
		if err != nil {
			published(false)
			return tools.PromotedProgram{}, err
		}
		body, err := literaljson.Marshal(RunningProgramResult{
			ProgramID: e.run.root.Identity.ProgramID, State: api.CommandProgramStateRunning, Handle: handle,
			NextCalls: jobControls(ctx, r.Supervisor, e.callTC, handle),
		})
		if err != nil {
			published(false)
			return tools.PromotedProgram{}, err
		}
		facts := tools.ApplyRefusalFacts(guidance.ToolResultFacts{}, stamped)
		content := r.renderParkedResult(ctx, e.run, string(body), facts)
		return tools.PromotedProgram{Handle: handle, Result: content, Delivery: published}, nil
	})
	if err != nil && !errors.Is(err, tools.ErrWaitEnded) {
		slog.WarnContext(ctx, "could not continue parked program", "program_id", e.run.root.Identity.ProgramID, "error", err)
	}
}
