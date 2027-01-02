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
		content = r.renderParkedResult(ctx, run, content, raisedFacts(run), ending.feedback)
	}
	// A job that goes on from the program has taken over its fires.
	if !ending.continued.Load() {
		parked.HoldUntilTold(func() { tools.ReleaseFires(ending.fires) })
	}
	parked.Settle(ctx, content, ending.shownEnds(run), err)
}

// raisedFacts reads what the program raised so far and no result told.
func raisedFacts(run *programRun) guidance.ToolResultFacts {
	var facts guidance.ToolResultFacts
	run.tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		run.tc.Effects.LeftOut.State(out)
		facts = out.Facts
	})
	return facts
}

func (r *ProgramRuntime) renderParkedResult(ctx context.Context, run *programRun, content string, facts, extra guidance.ToolResultFacts) string {
	if r.PostTool == nil || r.Sessions == nil || run.tc.Effects.Out == nil {
		return content
	}
	sess, err := r.Sessions.Get(ctx, run.tc.Identity.SessionID)
	if err != nil || sess == nil {
		return content
	}
	if extra.Confine.Applied {
		facts.Confine = facts.Confine.WithoutStageReports()
	}
	facts = facts.Merge(extra)
	return r.PostTool(ctx, sess, run.tool, run.envelope, content, 0, facts)
}

// continueParkedAsJob promotes a parked program to a running background job
// with its handle and output so far, without stopping it.
func (r *ProgramRuntime) continueParkedAsJob(ctx context.Context, e *programEvaluation, ending *programEnding) (tools.PromotedProgram, error) {
	select {
	case <-ending.done:
		return tools.PromotedProgram{}, tools.ErrWaitEnded
	default:
	}
	delivery := make(chan bool, 1)
	var told []api.ToolFeedback
	published := func(won bool) {
		if won {
			ending.told = told
		}
		delivery <- won
	}
	job, err := r.startProgramJob(ctx, e, ending, e.call.started, delivery)
	if err != nil {
		published(false)
		return tools.PromotedProgram{}, err
	}
	body, err := literaljson.Marshal(r.runningProgram(ctx, e, job))
	if err != nil {
		published(false)
		return tools.PromotedProgram{}, err
	}
	// One read serves the result and what the end leaves out, so nothing raised meanwhile is told twice.
	raised := raisedFacts(e.run)
	told = raised.Feedback
	facts := tools.ApplyRefusalFacts(guidance.ToolResultFacts{}, job.stamped)
	content := r.renderParkedResult(ctx, e.run, string(body), raised, facts)
	return tools.PromotedProgram{Handle: job.handle, Result: content, Delivery: published}, nil
}

// promoteParked continues a program as a job and ends its wait, so that the agent
// learns of a refused program that failed while the command goes on.
func (r *ProgramRuntime) promoteParked(ctx context.Context, e *programEvaluation, ending *programEnding, parked tools.ParkedProgram) {
	err := parked.Promote(ctx, func() (tools.PromotedProgram, error) {
		return r.continueParkedAsJob(ctx, e, ending)
	})
	if err != nil && !errors.Is(err, tools.ErrWaitEnded) {
		slog.WarnContext(ctx, "could not continue parked program", "program_id", e.run.root.Identity.ProgramID, "error", err)
	}
}
