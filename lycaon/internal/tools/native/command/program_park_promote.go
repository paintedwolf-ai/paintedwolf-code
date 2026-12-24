package command

import (
	"context"
	"errors"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func (r *ProgramRuntime) settleParked(ctx context.Context, run *programRun, ending *programEnding, parked tools.ParkedProgram) {
	r.recordDetachedSettlement(ctx, run, ending)
	content, err := ending.content()
	if err == nil {
		content = settlePendingVerify(ctx, r, run, content)
		content = r.renderParkedResult(ctx, run, content, guidance.ToolResultFacts{})
	}
	parked.Settle(ctx, content, err)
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
			facts.Confine.Refusals = confine.SandboxRefusals{}
		}
		facts = facts.Merge(extra)
		facts.SourceNav.Edits = slices.Clone(out.FileEdits)
	})
	content, _ = r.PostTool(ctx, sess, run.tool, run.envelope, content, 0, facts)
	return content
}

// promoteParked continues a refused stage as a job and resumes the current wait.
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
			ProgramID: e.run.root.Identity.ProgramID, State: api.CommandProgramStateRunning,
			ProgramBackgroundJob: jobHandoff(ctx, r.Supervisor, nil, e.callTC, handle),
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
		slog.WarnContext(ctx, "could not continue refused parked program", "program_id", e.run.root.Identity.ProgramID, "error", err)
	}
}
