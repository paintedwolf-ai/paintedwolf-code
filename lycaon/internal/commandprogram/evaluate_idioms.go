package commandprogram

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

const procSubstPrefix = "/dev/fd/"

type procSubstPipeWriter struct {
	pipe *BytePipe
	wait *ExecutionWait
}

func (w procSubstPipeWriter) Write(p []byte) (int, error) {
	n, _, err := w.pipe.write(p, w.wait)
	return n, err
}

func (w procSubstPipeWriter) AddOrigins(held bool, urls []string) { w.pipe.AddOrigins(held, urls) }

func (w procSubstPipeWriter) WithActivity(activity *ExecutionWait) io.Writer {
	w.wait = activity
	return w
}

func (w procSubstPipeWriter) Close() error {
	return w.CloseWithError(nil)
}

func (w procSubstPipeWriter) CloseWithError(err error) error {
	return w.pipe.CloseProducer(err)
}

type procSubstStagedOutput struct {
	mu     sync.Mutex
	writer io.WriteCloser
	closed bool
}

func (o *procSubstStagedOutput) AddOrigins(held bool, urls []string) {
	addStreamOrigins(o.writer, held, urls)
}

// NewProcessSubstitutionStagedOutput adapts a process-substitution writer
// to the StagedOutput interface.
func NewProcessSubstitutionStagedOutput(writer io.WriteCloser) StagedOutput {
	return &procSubstStagedOutput{writer: writer}
}

func (o *procSubstStagedOutput) Write(p []byte) (int, error) {
	return o.writer.Write(p)
}

func (o *procSubstStagedOutput) WithActivity(activity *ExecutionWait) io.Writer {
	return (Streams{Output: o.writer}).WithActivity(activity).Output
}

func (o *procSubstStagedOutput) closeOnce() error {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return nil
	}
	o.closed = true
	o.mu.Unlock()
	return o.writer.Close()
}

func (o *procSubstStagedOutput) Publish(context.Context) (OutputPublished, error) {
	return OutputPublished{}, o.closeOnce()
}

func (o *procSubstStagedOutput) Abandon(context.Context) error {
	return o.closeOnce()
}

type procSubstEntry struct {
	part         commandsurface.SubstitutionPart
	fd           int
	path         string
	pipe         *BytePipe
	run          *childRun
	frame        *frame
	cancel       context.CancelCauseFunc
	done         chan struct{}
	err          error
	completionMu sync.Mutex
	unblock      func()
}

type procSubstScope struct {
	mu      sync.Mutex
	entries []*procSubstEntry
}

func (s *procSubstScope) add(entry *procSubstEntry) {
	s.mu.Lock()
	s.entries = append(s.entries, entry)
	s.mu.Unlock()
}

// ProcessSubstitute evaluates a reached <(list) or >(list) unit concurrently
// in an isolated frame connected by a bounded BytePipe, returning the typed
// ProcessSubstitution handle bound into the expanded Field.
func (e *evaluation) ProcessSubstitute(ctx context.Context, scope ExpansionScope, request SubstitutionRequest) (*ProcessSubstitution, error) {
	view, ok := scope.(frameScope)
	f := view.frame
	// Every statement settles its substitutions before returning.
	if !ok || f.e != e || !f.inStatement || f.procSubst == nil {
		return nil, errors.New("process substitution scope is not a statement frame of this evaluation")
	}
	part := request.Unit
	op := part.Operator
	if op != "<(" && op != ">(" {
		op = "<("
	}
	if err := f.reachPart(ctx, part.SyntaxLocation); err != nil {
		return nil, err
	}
	run, err := f.beginRecorded(ctx, part.SyntaxLocation, op)
	if err != nil {
		return nil, err
	}
	run.producer = false
	subCtx, cancel := context.WithCancelCause(ctx)
	budget, err := NewByteBudget("stream_bytes", e.limits["stream_bytes"])
	activity, _ := f.wait.Fork()
	var pipe *BytePipe
	if err == nil {
		pipe, err = NewBytePipe(subCtx, budget, nil)
	}
	if err != nil {
		cancel(nil)
		activity.finish()
		run.close(ctx)
		return nil, err
	}
	latch := f.state.latch
	if op == "<(" {
		latch = latch.Stream()
	}
	g, release, err := f.isolate(subCtx, latch)
	if err != nil {
		cancel(nil)
		activity.finish()
		_ = pipe.CloseConsumer()
		run.close(ctx)
		return nil, f.expansionRefusal(subCtx, part.SyntaxLocation, err)
	}
	g.wait = activity
	g.io.wait = activity
	fd, path := e.allocateProcSubstFD()
	g.parent, g.loops, g.returnable = run.inv, 0, false
	g.state.options.errexit = false
	g.io.streams = f.io.streams
	if !f.io.redirected(2) {
		g.io.setWriter(2, &syncWriter{w: f.io.streams.Error})
	}
	var subst *ProcessSubstitution
	var procInput *sharedInput
	if op == "<(" {
		g.producerPipe = pipe
		g.io.setStdin(NullInput())
		g.io.setWriter(1, pipe)
		subst = NewProcessSubstitution(path, op, func() (io.ReadCloser, bool) {
			return pipeConsumer{pipe: pipe, wait: f.wait}, true
		}, nil)
	} else {
		procInput = newSharedInput(pipe.ConsumerEnd(), pipe.CloseConsumer)
		g.io.setStdin(procInput)
		if !f.io.redirected(1) {
			g.io.setWriter(1, &syncWriter{w: f.io.streams.Output})
		}
		subst = NewProcessSubstitution(path, op, nil, func() (ProcessSubstitutionWriter, bool) {
			return procSubstPipeWriter{pipe: pipe}, true
		})
	}
	subst.pipe = pipe
	entry := &procSubstEntry{
		part:   part,
		fd:     fd,
		path:   path,
		pipe:   pipe,
		run:    run,
		frame:  g,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	f.procSubst.add(entry)
	go func() {
		defer g.wait.finish()
		defer entry.complete()
		defer release()
		defer cancel(nil)
		_, runErr := g.statements(subCtx, part.Statements)
		if op == "<(" && errors.Is(runErr, ErrConsumerClosed) && pipe.Completion().Termination == StreamConsumerClosed {
			runErr = nil
		}
		if trapErr := runExitTrap(subCtx, g, runErr); trapErr != nil && runErr == nil {
			runErr = trapErr
		}
		var streamLimit *StreamLimitError
		if errors.As(runErr, &streamLimit) {
			runErr = g.refuseLimit(part.SyntaxLocation, streamLimit.Limit, streamLimit.Observed)
		}
		if op == "<(" {
			var incomplete error
			if runErr != nil {
				incomplete = ErrStageIncomplete
			} else if _, stopped := g.state.latch.Stop(); stopped {
				incomplete = ErrStageIncomplete
			}
			_ = pipe.CloseProducer(incomplete)
		} else {
			_ = procInput.closeScope()
		}
		entry.err = runErr
	}()
	return subst, nil
}

func (s *procSubstScope) finish(ctx context.Context, f *frame, stmtErr error) error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if len(s.entries) == 0 {
		s.mu.Unlock()
		return nil
	}
	entries := append([]*procSubstEntry(nil), s.entries...)
	s.entries = nil
	s.mu.Unlock()
	stop, stopped := f.state.latch.Stop()
	var incomplete error
	if stmtErr != nil || stopped {
		incomplete = ErrStageIncomplete
	}
	cancelCause := procSubstCancelCause(ctx, stop, stopped)
	for _, entry := range entries {
		if entry.part.Operator == ">(" {
			_ = entry.pipe.CloseProducer(incomplete)
			if stmtErr != nil || stopped {
				entry.cancel(cancelCause)
			}
		} else {
			_ = entry.pipe.CloseConsumer()
			if stmtErr != nil || stopped {
				entry.cancel(cancelCause)
			} else {
				entry.cancel(ErrConsumerClosed)
			}
		}
	}
	var firstErr error
	for _, entry := range entries {
		waitErr := entry.wait(ctx, f.wait)
		f.e.releaseProcSubstFD(entry.fd)
		if waitErr != nil && firstErr == nil {
			firstErr = waitErr
		}
		if err := entry.settle(ctx, f); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func procSubstCancelCause(ctx context.Context, stop HostStop, stopped bool) error {
	if stopped {
		if stop.Kind == StopInterrupted && stop.Cause == InterruptConsumerClosed {
			return ErrConsumerClosed
		}
		return &AdmissionStoppedError{Stop: stop}
	}
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return ErrConsumerClosed
}

func (entry *procSubstEntry) settle(ctx context.Context, f *frame) error {
	g := entry.frame
	err := entry.err
	status := g.state.control.Status()
	if entry.part.Operator == "<(" && err == nil && entry.isExpectedConsumerClosure() {
		status = 0
	}
	result := ordinaryResult(status)
	endedByUs := false
	if stop, ok := g.state.latch.Stop(); ok {
		if entry.part.Operator == "<(" && g.state.latch.Contained() && stop.Kind == StopInterrupted && stop.Cause == InterruptConsumerClosed {
			endedByUs = true
			if g.publish.eligible() {
				result = ordinaryResult(0)
			} else {
				result = stop.Result
			}
		} else {
			result = stop.Result
		}
	}
	entry.run.settle(ctx, result, err)
	if !endedByUs || !g.publish.eligible() {
		var publishReason string
		if !result.PublicationEligible || !g.publish.eligible() {
			publishReason = g.publish.ineligibilityReason()
			if publishReason == "" {
				publishReason = ineligibilityReason(entry.part.Operator, result)
			}
		}
		f.publish.markWithReason(result.PublicationEligible && g.publish.eligible(), publishReason)
	}
	if g.state.latch.Contained() {
		// The consumer closed the stream; the producer's receipt keeps the
		// interruption and the consuming program continues.
		err = nil
	}
	if stop, ok := f.state.latch.Stop(); ok {
		if err != nil {
			return err
		}
		if f.state.latch.Contained() {
			return ErrConsumerClosed
		}
		return &AdmissionStoppedError{Stop: stop}
	}
	return err
}

func (entry *procSubstEntry) isExpectedConsumerClosure() bool {
	if entry.pipe.Completion().Termination == StreamConsumerClosed {
		if last := entry.frame.state.last; last == nil || errors.Is(last.Diagnostic, ErrConsumerClosed) {
			return true
		}
	}
	if last := entry.frame.state.last; last != nil && toolcontract.IsExternalLaunchForm(last.Command) {
		var executor ExecutorClosure
		if errors.As(last.Diagnostic, &executor) && executor.ExpectedConsumerClosure() {
			return true
		}
	}
	return false
}

func (e *evaluation) allocateProcSubstFD() (int, string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.procSubstFDs == nil {
		e.procSubstFDs = map[int]bool{}
	}
	fd := 63
	for fd >= 10 && e.procSubstFDs[fd] {
		fd--
	}
	if fd < 10 {
		fd = 63 + len(e.procSubstFDs)
	}
	e.procSubstFDs[fd] = true
	return fd, fmt.Sprintf("%s%d", procSubstPrefix, fd)
}

func (e *evaluation) releaseProcSubstFD(fd int) {
	e.mu.Lock()
	delete(e.procSubstFDs, fd)
	e.mu.Unlock()
}

func runArithmeticCommand(ctx context.Context, f *frame, s commandsurface.Statement, c commandsurface.ArithmeticCommand) error {
	var value int64
	prevented, err := f.expanding(ctx, s.SyntaxLocation, func(g *frame) error {
		var evalErr error
		value, evalErr = g.state.expander.EvaluateArithmeticCommand(ctx, g.scope(), c)
		return evalErr
	})
	if prevented || err != nil {
		return err
	}
	status := 1
	if value != 0 {
		status = 0
	}
	return f.builtinStatus(s.SyntaxLocation, "((", status)
}

func runTrapCommand(f *frame, s commandsurface.Statement, c commandsurface.TrapCommand) error {
	f.state.exitTrap = exitTrap{statements: c.Statements, unit: f.unit, sourceUnit: f.parent.SourceUnitID, shared: f.functions > 0 || f.sources > 0}
	return f.builtinStatus(s.SyntaxLocation, "trap", 0)
}

func runExitTrap(ctx context.Context, f *frame, bodyErr error) error {
	trap := f.state.exitTrap
	f.state.exitTrap = exitTrap{}
	if len(trap.statements) == 0 {
		return nil
	}
	g := *f
	g.unit, g.parent.SourceUnitID = trap.unit, trap.sourceUnit
	if _, stopped := f.state.latch.Stop(); stopped || bodyErr != nil {
		if g.state.latch.halted(bodyErr) {
			g.starts.recordUnstarted(g.parent.SourceUnitID, leftStatement{shared: trap.shared, atExit: true}, trap.statements)
		}
		// Trap bodies do not run when the program body already failed with a host or syntax error.
		return nil
	}
	before := *f.state.control
	f.state.control.ResumeForTrap()
	_, err := g.statements(ctx, trap.statements)
	if err != nil {
		return err
	}
	if !f.state.control.Exited() {
		f.state.control.RestoreAfterTrap(before)
	}
	return nil
}

func expandAssignmentList(ctx context.Context, f *frame, items []commandsurface.Assignment) ([]assignment, error) {
	out := make([]assignment, 0, len(items))
	for _, item := range items {
		a := assignment{loc: item.SyntaxLocation, name: item.Name, text: item.Text, appendMode: item.Append}
		if item.Array != nil {
			fields, err := f.expandWords(ctx, item.Array)
			if err != nil {
				return nil, err
			}
			a.array, a.items = true, make([]scalarAssignment, len(fields))
			for i, field := range fields {
				a.items[i] = scalarAssignment{value: field.Value, missingFolder: f.state.expander.missingFolder(field)}
			}
			out = append(out, a)
			continue
		}
		if item.Index != nil {
			index, err := f.state.expander.EvaluateArithmeticNode(ctx, f.scope(), item.Index, item.Span)
			if err != nil {
				var expErr *ExpansionError
				if errors.As(err, &expErr) && expErr.Code.String() == policycode.SecretValueOpaque.String() {
					expErr.OpaqueOperation = "subscript"
				}
				return nil, err
			}
			a.index, a.hasIndex = index, true
		}
		field, err := f.state.expander.ExpandScalarField(ctx, f.scope(), item.Value)
		if err != nil {
			return nil, err
		}
		a.value, a.unset = field.Value, field.UnsetExpansions()
		a.missingFolder = f.state.expander.missingFolder(field)
		out = append(out, a)
	}
	return out, nil
}

func (a assignment) apply(ctx context.Context, vars *Variables) error {
	switch {
	case a.array:
		return vars.assignArray(ctx, a.name, a.items, a.appendMode)
	case a.hasIndex:
		return vars.assignIndex(ctx, a.name, a.index, a.scalar(), a.appendMode)
	default:
		if err := a.scalar().apply(ctx, vars, a.name, a.appendMode); err != nil {
			return err
		}
		return vars.describe(ctx, a.name, a.text)
	}
}

func (entry *procSubstEntry) complete() {
	entry.completionMu.Lock()
	defer entry.completionMu.Unlock()
	if entry.unblock != nil {
		entry.unblock()
		entry.unblock = nil
	}
	close(entry.done)
}

func (entry *procSubstEntry) wait(ctx context.Context, activity *ExecutionWait) error {
	entry.completionMu.Lock()
	select {
	case <-entry.done:
		entry.completionMu.Unlock()
		return nil
	default:
	}
	unblock, err := activity.Block(ctx, WaitState{})
	if err != nil {
		entry.completionMu.Unlock()
		cancelErr := err
		if cause := context.Cause(ctx); cause != nil && errors.Is(err, ctx.Err()) {
			cancelErr = cause
		}
		entry.cancel(cancelErr)
		<-entry.done
		return err
	}
	entry.unblock = unblock
	entry.completionMu.Unlock()
	<-entry.done
	return nil
}
