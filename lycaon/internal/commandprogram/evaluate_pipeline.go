package commandprogram

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/personwait"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ErrStageIncomplete ends the input of a stage whose producer was stopped or refused.
// The producer reports that itself.
var ErrStageIncomplete = errors.New("pipeline producer did not complete its stream")

// pipelineStages flattens a | tree into its ordered stage statements. A stage
// carrying its own modifiers or redirects is a stage, not a further pipe. A
// caller may ask for the further pipes as well.
func pipelineStages(c commandsurface.BinaryCommand, further ...func(commandsurface.Statement)) []commandsurface.Statement {
	var out []commandsurface.Statement
	var walk func(commandsurface.Statement)
	walk = func(s commandsurface.Statement) {
		if b, ok := s.Command.(commandsurface.BinaryCommand); ok && b.Operator == "|" && !s.Negated && !s.Background && len(s.Redirects) == 0 {
			for _, visit := range further {
				visit(s)
			}
			walk(b.Left)
			walk(b.Right)
			return
		}
		out = append(out, s)
	}
	walk(c.Left)
	walk(c.Right)
	return out
}

// pipelinePosition returns the source text on both sides of one stage.
func pipelinePosition(stages []commandsurface.Statement, index int) toolcontract.PipelinePosition {
	text := func(side []commandsurface.Statement) string {
		commands := make([]string, len(side))
		for i, stage := range side {
			commands[i] = stage.PipelineText
		}
		return strings.Join(commands, " | ")
	}
	return toolcontract.PipelinePosition{Before: text(stages[:index]), After: text(stages[index+1:])}
}

type stageResult struct {
	executionID string
	command     string
	result      toolcontract.ProducerResult
	cause       error
	err         error
	external    bool
	redirects   []*descriptorScope
}

// pipeline runs every stage concurrently in an isolated frame joined by metered
// byte pipes. Each stage closes its own endpoints when it settles, and every
// pipe is closed before return, so cancellation or an early consumer can never
// leave a producer blocked. SettlePipeline keeps every producer's outcome.
func (f *frame) pipeline(ctx context.Context, s commandsurface.Statement, c commandsurface.BinaryCommand) error {
	stages := pipelineStages(c)
	if int64(len(stages)) > f.e.limits["pipeline_stages"] {
		return f.refuseLimit(s.SyntaxLocation, "pipeline_stages", int64(len(stages)))
	}
	run, err := f.beginRecorded(ctx, s.SyntaxLocation, toolcontract.ConstructPipeline)
	if err != nil {
		return err
	}
	defer run.close(ctx)
	pctx, cancel := context.WithCancel(personwait.WithGroup(ctx))
	defer cancel()
	activities := make([]*ExecutionWait, len(stages))
	for i := range activities {
		activities[i], _ = f.wait.Fork()
	}
	defer func() {
		for _, a := range activities {
			a.finish()
		}
	}()
	pipes, err := openPipelineLinks(pctx, stages, f.e.limits["stream_throughput_bytes"], f.e.ports.Memory)
	if err != nil {
		return err
	}
	defer pipes.close()
	stderr := &syncWriter{w: f.io.streams.Error}
	frames := make([]*frame, len(stages))
	latches := make([]*OutcomeLatch, len(stages))
	stageInputs := make([]*sharedInput, len(stages))
	defer func() {
		for _, in := range stageInputs {
			if in != nil {
				_ = in.closeScope()
			}
		}
	}()
	releases := make([]func(), 0, len(stages))
	defer func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
	}()
	for i := range stages {
		latches[i] = &OutcomeLatch{stage: true}
		g, release, err := f.isolate(pctx, latches[i])
		if err != nil {
			return f.stateRefusal(pctx, s.SyntaxLocation, err)
		}
		releases = append(releases, release)
		g.wait = activities[i]
		g.io.wait = g.wait
		g.parent, g.loops, g.returnable = run.inv, 0, false
		g.pipelinePosition = pipelinePosition(stages, i).Within(f.pipelinePosition)
		g.io.streams = f.io.streams
		if !f.io.redirected(2) {
			g.io.setWriter(2, stderr)
		}
		if i > 0 {
			pipe := pipes[i-1]
			in := newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)
			stageInputs[i] = in
			g.io.setStdin(in)
		}
		if i < len(pipes) {
			g.producerPipe = pipes[i]
			g.io.setWriter(1, pipes[i])
		}
		frames[i] = g
	}
	unblock, err := f.wait.Block(ctx, WaitState{})
	if err != nil {
		return err
	}
	defer unblock()
	results := make([]stageResult, len(stages))
	ended, readings := f.judgeStages(ctx, stages, frames, pipes, results)
	var wg sync.WaitGroup
	for i := range stages {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer frames[i].wait.finish()
			results[i] = frames[i].stage(judgedContext(pctx, readings[i]), stages[i])
			if i < len(pipes) {
				_ = pipes[i].CloseProducer(results[i].incomplete())
			}
			if stageInputs[i] != nil {
				_ = stageInputs[i].closeScope()
			}
			if ended != nil {
				close(ended[i])
			}
		}(i)
	}
	wg.Wait()
	f.state.latch.settleStages(latches)
	return f.settlePipeline(ctx, run, pipes, results)
}

// judgeStages gives each stage of a program with checks its own record of
// unhandled failures and the stages before it, and reads the source for a check
// that judges them. The channels it returns close as the stages end; they are nil
// for a program without checks. The readings are those of the judged stages.
func (f *frame) judgeStages(ctx context.Context, stages []commandsurface.Statement, frames []*frame, pipes []*BytePipe, results []stageResult) ([]chan struct{}, []SourceReading) {
	readings := make([]SourceReading, len(stages))
	if len(f.e.ports.Checks.All()) == 0 {
		return nil, readings
	}
	enclosing := f.check
	if f.failureHandled {
		enclosing = nil
	}
	upstream := upstreamStages{}
	checks := f.e.ports.Checks
	judged := checks.judged(f.parent.SourceUnitID, stages)
	if judged > 0 {
		upstream.judged, upstream.directory = true, f.state.directory
		upstream.moved, upstream.altered = f.started()
		upstream.reading, upstream.work = checks.read(ctx), &judgedWork{parent: f.work}
		for i := range judged {
			readings[i] = upstream.reading
		}
	}
	ended, scopes := make([]chan struct{}, len(frames)), make([]*checkScope, len(frames))
	for i, stage := range frames {
		ended[i], scopes[i] = make(chan struct{}), &checkScope{parent: enclosing}
		stage.check, stage.failureHandled = scopes[i], false
		stage.judged = stage.judged || i < judged
		if i < judged {
			stage.work = upstream.work
		}
		if i > 0 {
			before := upstream
			before.pipes, before.results, before.scopes, before.ended = pipes[:i], results[:i], scopes[:i], ended[:i]
			stage.upstream = &before
		}
	}
	return ended, readings
}

// stageOutcomes states what consecutive stages of a pipeline produced and the
// first error among them. The last of them has no reader here to close it.
func stageOutcomes(pipes []*BytePipe, results []stageResult) (outcomes []PipelineStageOutcome, stageErr error) {
	outcomes = make([]PipelineStageOutcome, len(results))
	for i, r := range results {
		outcomes[i] = PipelineStageOutcome{ExecutionID: r.executionID, Result: r.result, RequiredInputComplete: true}
		if i > 0 {
			termination := pipes[i-1].Completion().Termination
			outcomes[i].RequiredInputComplete = termination == StreamEOF || termination == StreamConsumerClosed
		}
		// The native byte-endpoint exception never applies to an external
		// producer; only the executor's own SIGPIPE classification may.
		var executor ExecutorClosure
		if i+1 < len(results) && errors.As(r.cause, &executor) {
			outcomes[i].Closure = ExternalConsumerClosure(executor, r.executionID, results[i+1].executionID)
		} else if i+1 < len(results) && !r.external {
			outcomes[i].Closure = NativeConsumerClosure(pipes[i], r.cause, r.executionID, results[i+1].executionID)
		}
		if stageErr == nil && r.err != nil {
			stageErr = r.err
		}
	}
	return outcomes, stageErr
}

func (f *frame) settlePipeline(ctx context.Context, run *childRun, pipes []*BytePipe, results []stageResult) error {
	outcomes, stageErr := stageOutcomes(pipes, results)
	out, settleErr := SettlePipeline(run.inv.Identity.ExecutionID, outcomes, f.state.latch)
	if ctx.Err() != nil && stageErr == nil {
		stageErr = f.interrupt(ctx)
	}
	// The pipeline receipt describes its producers. A destination has
	// its own receipt and can still change the status seen by the caller.
	aggregate := pipelineResult(out)
	if stop, ok := f.state.latch.Stop(); ok {
		aggregate = stop.Result
	}
	run.record.ConsumerClosedExecutions = out.ConsumerClosedExecutions
	run.settle(ctx, aggregate, errors.Join(stageErr, settleErr))
	allowPublication := out.PublicationEligible && stageErr == nil && settleErr == nil && f.state.latch.withRecordingError(nil) == nil
	var pipelineReason string
	if !out.PublicationEligible {
		for i, stage := range outcomes {
			if !stage.Result.PublicationEligible {
				cmd := results[i].command
				pipelineReason = ineligibilityReason(cmd, stage.Result)
				break
			}
		}
	}
	if !allowPublication && pipelineReason == "" {
		pipelineReason = "the command did not finish"
	}
	var cleanupErr error
	if allowPublication && f.pipelineRedirects != nil {
		for _, stage := range results {
			*f.pipelineRedirects = append(*f.pipelineRedirects, stage.redirects...)
		}
	} else {
		var changed bool
		var publicationErr error
		changed, publicationErr, cleanupErr = finishPipelineRedirects(ctx, outcomes, results, allowPublication, pipelineReason)
		if changed {
			out, settleErr = SettlePipeline(run.inv.Identity.ExecutionID, outcomes, f.state.latch)
			aggregate = pipelineResult(out)
			stageErr = errors.Join(stageErr, publicationErr)
		}
	}
	f.publish.markWithReason(out.PublicationEligible, pipelineReason)
	f.state.pipeStatus = out.PipeStatuses
	f.state.hasSinglePipe = false
	f.state.vars.SetPipeStatus(out.PipeStatuses)
	cause := InterruptProgramStopped
	if stop, ok := f.state.latch.Stop(); ok && stop.Kind == StopInterrupted {
		cause = stop.Cause
	}
	if err := f.state.control.RecordWithCause(run.inv.Identity.ExecutionID, aggregate, true, false, cause); err != nil {
		return err
	}
	if stop, ok := f.state.latch.Stop(); ok {
		for _, r := range results {
			if r.executionID == stop.ExecutionID && r.err != nil {
				return errors.Join(r.err, cleanupErr)
			}
		}
		if stageErr != nil {
			return errors.Join(stageErr, cleanupErr)
		}
		return errors.Join(&AdmissionStoppedError{Stop: stop}, cleanupErr)
	}
	return errors.Join(stageErr, settleErr, cleanupErr)
}

func pipelineResult(out PipelineOutcome) toolcontract.ProducerResult {
	return toolcontract.ProducerResult{
		Status: out.Status, Terminal: toolcontract.ProducerCompleted, EffectCertainty: toolcontract.EffectNone,
		Complete: out.Complete, PublicationEligible: out.PublicationEligible, PublicationBasis: out.PublicationBasis,
	}
}

// finishPipelineRedirects applies the complete pipeline's eligibility to stage
// destinations. A failed publish affects the stage status and prevents later
// staged destinations from publishing.
func finishPipelineRedirects(ctx context.Context, outcomes []PipelineStageOutcome, results []stageResult, publish bool, reason string) (bool, error, error) {
	var failed bool
	var publicationErr, cleanupErr error
	for i, stage := range results {
		for _, scope := range stage.redirects {
			if scope == nil {
				continue
			}
			finishCtx := ctx
			if !publish {
				finishCtx = context.WithoutCancel(ctx)
				if reason != "" {
					scope.frame.publish.markWithReason(false, reason)
				}
			}
			err := scope.finish(finishCtx, publish)
			if !publish {
				cleanupErr = errors.Join(cleanupErr, err)
				continue
			}
			if err == nil && scope.frame.publish.eligible() {
				continue
			}
			failed, publish = true, false
			if reason == "" {
				reason = "an earlier output could not be written"
			}
			publicationErr = errors.Join(publicationErr, err)
			outcomes[i].Result = ordinaryResult(scope.frame.state.control.Status())
			outcomes[i].Result.PublicationEligible = false
			outcomes[i].Closure = ConsumerClosure{}
		}
	}
	return failed, publicationErr, cleanupErr
}

// stage runs one stage statement and reports its producer: the stage's last
// settled execution when it carries the stage's final status, otherwise an
// aggregation-only record of that status (exit, negation, bookkeeping).
func (g *frame) stage(ctx context.Context, s commandsurface.Statement) stageResult {
	var redirects []*descriptorScope
	g.pipelineRedirects = &redirects
	_, err := g.statement(ctx, s)
	if consumerClosedStream(g.producerPipe, err) {
		err = nil
	}
	if trapErr := runExitTrap(ctx, g, err); trapErr != nil && err == nil {
		err = trapErr
	}
	out := stageResult{err: err, redirects: redirects}
	_, stopped := g.state.latch.Stop()
	if last := g.state.last; last != nil && (stopped || last.Result.Status == g.state.control.Status()) {
		out.executionID, out.command, out.result, out.cause, out.external = last.Identity.ExecutionID, last.Command, last.Result, last.Diagnostic, toolcontract.IsExternalLaunchForm(last.Command)
		return out
	}
	out.executionID = uuid.NewString()
	out.result = ordinaryResult(g.state.control.Status())
	if stop, ok := g.state.latch.Stop(); ok {
		out.result = stop.Result
	}
	return out
}

// A link owns the mappings it acquires, including during partial setup.
type pipelineLinks []*BytePipe

func openPipelineLinks(ctx context.Context, stages []commandsurface.Statement, limit int64, memory *toolcontract.ProgramMemory) (pipelineLinks, error) {
	links := make(pipelineLinks, 0, len(stages)-1)
	for i := 1; i < len(stages); i++ {
		budget, err := NewByteBudget("stream_throughput_bytes", limit)
		if err != nil {
			links.close()
			return nil, err
		}
		pipe, err := NewBytePipe(ctx, budget, memory)
		if err != nil {
			links.close()
			return nil, err
		}
		if isPrivateNegotiableLink(stages[i-1], stages[i]) {
			pipe.EnableStageNegotiation()
		}
		links = append(links, pipe)
	}
	return links, nil
}

func (links pipelineLinks) close() {
	for _, pipe := range links {
		_ = pipe.CloseConsumer()
		pipe.ReleaseMappings()
	}
}

func isPrivateNegotiableLink(left, right commandsurface.Statement) bool {
	if left.Negated || left.Background || len(left.Redirects) > 0 {
		return false
	}
	if right.Negated || right.Background || len(right.Redirects) > 0 {
		return false
	}
	_, leftSimple := left.Command.(commandsurface.SimpleCommand)
	_, rightSimple := right.Command.(commandsurface.SimpleCommand)
	return leftSimple && rightSimple
}

func (r stageResult) incomplete() error {
	t := r.result.Terminal
	if r.err != nil || !r.result.StopCode.IsZero() || (t != toolcontract.ProducerCompleted && t != toolcontract.ProducerFailed) {
		return ErrStageIncomplete
	}
	return nil
}
