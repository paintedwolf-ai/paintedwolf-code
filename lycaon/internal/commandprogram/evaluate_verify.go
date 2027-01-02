package commandprogram

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// checkScope notes the statements that failed where nothing in the checked
// commands handled the failure, which are those set -e would exit at. A later
// success does not take the failure back.
type checkScope struct {
	parent *checkScope
	mu     sync.Mutex
	failed int
}

func (c *checkScope) fail(status int) {
	for ; c != nil; c = c.parent {
		c.mu.Lock()
		c.failed = status
		c.mu.Unlock()
	}
}

func (c *checkScope) failure() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failed
}

// judgedWork notes what the commands a check judges were for, in every check
// around them.
type judgedWork struct {
	parent            *judgedWork
	mu                sync.Mutex
	bookkeeping, more bool
}

func (w *judgedWork) note(bookkeeping bool) {
	for ; w != nil; w = w.parent {
		w.mu.Lock()
		w.bookkeeping, w.more = w.bookkeeping || bookkeeping, w.more || !bookkeeping
		w.mu.Unlock()
	}
}

// onlyBookkeeping reports that the commands did nothing but change the
// session's own records.
func (w *judgedWork) onlyBookkeeping() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.bookkeeping && !w.more
}

// noteFailure records a failed statement for the checks around it. A producer
// its reader closed is judged by the pipeline it belongs to.
func (f *frame) noteFailure(s commandsurface.Statement) {
	if f.check == nil || f.failureHandled || !f.failedStatement(s) {
		return
	}
	status := f.state.control.Status()
	if last := f.state.last; last != nil && last.Result.Status == status {
		var closed ExecutorClosure
		if errors.As(last.Diagnostic, &closed) && closed.ExpectedConsumerClosure() {
			return
		}
	}
	f.check.fail(status)
}

// upstreamStages is what a verify in a pipeline judges: the stages before its
// own, which end without waiting for it.
type upstreamStages struct {
	pipes   []*BytePipe
	results []stageResult
	scopes  []*checkScope
	ended   []chan struct{}
	// judged reports that a check judges the first of the stages. directory,
	// moved and altered are then how they started, and reading is the reading of
	// the source opened for them.
	judged         bool
	directory      string
	moved, altered bool
	reading        SourceReading
	// work is what the judged stages did.
	work *judgedWork
}

// started compares where this frame's next command starts with the state the
// program started in, which a check's own text always runs from.
func (f *frame) started() (moved, altered bool) {
	start := f.e.pristine
	moved = f.state.directory != start.state.directory
	altered = len(f.state.functions) > 0 || len(f.prefix) > 0 || len(f.state.limits.pinned()) > 0 ||
		f.state.options.nounset != start.state.options.nounset ||
		f.io.redirected(0) || !IsNullInput(f.io.streams.Input) || !f.state.vars.same(start.state.vars, moved)
	return moved, altered
}

// settle waits for the stages and returns the pipeline status they have on
// their own. stopped reports that they did not all run to their end.
func (u *upstreamStages) settle(ctx context.Context) (status int, stopped bool, err error) {
	for _, ended := range u.ended {
		select {
		case <-ended:
		case <-ctx.Done():
			return 130, true, context.Cause(ctx)
		}
	}
	outcomes, stageErr := stageOutcomes(u.pipes, u.results)
	out, settleErr := SettlePipeline(uuid.NewString(), outcomes, &OutcomeLatch{})
	status = out.Status
	for _, scope := range u.scopes {
		if failed := scope.failure(); status == 0 && failed != 0 {
			status = failed
		}
	}
	return status, stageErr != nil || settleErr != nil || !out.Complete, nil //nolint:nilerr // The check is told that its input stopped.
}

// checkOutput passes a check's output on. It keeps accepting output after its
// reader stops, so a later stage that needs no more input cannot end or change
// a check.
type checkOutput struct {
	mu     sync.Mutex
	w      io.Writer
	second io.Writer
	closed bool
	// next is where the next output starts.
	next int64
}

func (o *checkOutput) Write(p []byte) (int, error) {
	_, _, err := o.pass(p)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// pass reports how many bytes the reader took and where they start in its
// stream. Output that it no longer takes is counted on from there.
func (o *checkOutput) pass(p []byte) (taken int, start int64, err error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	start = o.next
	if !o.closed {
		if located, ok := o.w.(LocatedWriter); ok {
			taken, start, err = located.WriteLocated(p)
		} else {
			taken, err = o.w.Write(p)
		}
		if errors.Is(err, ErrConsumerClosed) {
			o.closed, err = true, nil
		}
		if err != nil {
			return taken, start, err
		}
	}
	o.next = start + int64(len(p))
	if o.second != nil {
		_, err = o.second.Write(p)
	}
	return taken, start, err
}

func (r *CheckRun) output(w io.Writer) *checkOutput {
	return &checkOutput{w: w, second: r.Output}
}

// writer is the output for commands that write to it themselves. It keeps the
// source lines they record when its reader does.
func (o *checkOutput) writer(ctx context.Context, memory *toolcontract.ProgramMemory) io.Writer {
	if lines, ok := o.w.(SourceMappingRecorder); ok {
		return locatedCheckOutput{checkOutput: o, lines: lines, ctx: ctx, memory: memory}
	}
	return o
}

type locatedCheckOutput struct {
	*checkOutput
	lines  SourceMappingRecorder
	ctx    context.Context
	memory *toolcontract.ProgramMemory
}

func (o locatedCheckOutput) WriteLocated(p []byte) (int, int64, error) {
	taken, start, err := o.pass(p)
	if err != nil {
		return taken, start, err
	}
	return len(p), start, nil
}

func (o locatedCheckOutput) RecordSourceMapping(mapping toolcontract.StreamSourceMapping) error {
	return o.lines.RecordSourceMapping(mapping)
}

func (o locatedCheckOutput) MappingAdmission() (context.Context, *toolcontract.ProgramMemory) {
	return o.ctx, o.memory
}

// verifyCommand runs one verify command on behalf of a frame.
type verifyCommand struct {
	frame     *frame
	statement commandsurface.Statement
	check     *Check
}

// verify judges the stages before it, the text it was given to run, or an
// observation the host makes. Its status is the check's.
func (f *frame) verify(ctx context.Context, s commandsurface.Statement, fields Fields) error {
	if check := f.e.ports.Checks.at(f.parent.SourceUnitID, s.ID); check != nil {
		return verifyCommand{frame: f, statement: s, check: check}.execute(ctx)
	}
	if spec, ok, err := ResolveCommand(fields); err == nil && ok {
		if bound, err := f.e.ports.Binder.Bind(spec, fields); err == nil && bound.Help {
			return f.inProcess(ctx, s, spec.Name, func(context.Context, toolcontract.OperationInvocation) (toolcontract.ProducerResult, error) {
				return WriteCatalogHelp(spec, f.io.streams.Output)
			})
		}
	}
	return f.refuse(s.SyntaxLocation, policycode.CommandSyntaxUnsupported, "verify written out in the submitted command", nil)
}

func (v verifyCommand) execute(ctx context.Context) error {
	f, check, location := v.frame, v.check, v.statement.SyntaxLocation
	if check.Runs() && !check.Piped && f.functions > 0 && f.upstream != nil {
		refusal := f.refuse(location, policycode.CommandSyntaxUnsupported, "COMMAND | verify in the function's own body", nil)
		refusal.PipeStarted = true
		return refusal
	}
	run, err := f.beginRecorded(ctx, location, CheckCommand)
	if err != nil {
		return err
	}
	defer run.close(ctx)
	if !check.Runs() {
		result, err := v.observe(ctx)
		return f.settle(ctx, run, CallOutcome{Producer: result}, err)
	}
	checks := f.e.ports.Checks
	judged := checks.begin(v.started(ctx, run))
	var status int
	var stopped bool
	var work *judgedWork
	if check.Piped {
		status, stopped, err = v.judgeUpstream(ctx, judged)
		if f.upstream != nil {
			work = f.upstream.work
		}
	} else {
		work = &judgedWork{parent: f.work}
		status, stopped, err = v.runText(ctx, run, judged, work)
		endReading(ctx, judged.Reading)
	}
	stopped = stopped || err != nil
	if stopped && status == 0 {
		status = 1
	}
	checks.settle(judged, status, stopped, work.onlyBookkeeping())
	result := ordinaryResult(status)
	if stop, ok := f.state.latch.Stop(); ok {
		result = stop.Result
	} else if err != nil {
		result = ownerResult(err)
	} else if check.Piped && !stopped {
		result.Evidence = toolcontract.OperationEvidence{Kind: toolcontract.JudgedPipeline, EvidenceRef: run.inv.Identity.ParentExecutionID}
	}
	return f.settle(ctx, run, CallOutcome{Producer: result}, err)
}

// started is the check's run with the state its checked commands start in.
func (v verifyCommand) started(ctx context.Context, run *childRun) CheckRun {
	f, start := v.frame, v.frame.e.pristine.state.directory
	began := CheckRun{Check: v.check, ExecutionID: run.inv.Identity.ExecutionID, Directory: start, Altered: len(f.prefix) > 0, origin: start, round: f.round}
	if up := f.upstream; v.check.Piped && up != nil {
		began.Directory, began.Moved, began.Altered = up.directory, up.moved, up.altered || v.check.quoted
		began.Reading = up.reading
	} else if !v.check.Piped {
		began.Reading = f.e.ports.Checks.read(ctx)
	}
	return began
}

func (v verifyCommand) observe(ctx context.Context) (toolcontract.ProducerResult, error) {
	streams := v.frame.io.streams
	observed, err := v.check.Observe(ctx)
	if err != nil {
		var coded interface{ PolicyCode() policycode.Code }
		if ctx.Err() != nil || errors.As(err, &coded) {
			return ownerResult(err), err
		}
		_, err = fmt.Fprintf(streams.Error, "verify: %s\n", err)
		return ordinaryResult(1), err
	}
	if _, err := io.WriteString(streams.Output, observed.Text+"\n"); err != nil {
		return ownerResult(err), err
	}
	if observed.Passed {
		return ordinaryResult(0), nil
	}
	return ordinaryResult(1), nil
}

// judgeUpstream passes the checked output on and waits for the stages' status.
func (v verifyCommand) judgeUpstream(ctx context.Context, judged *CheckRun) (int, bool, error) {
	f := v.frame
	if f.upstream == nil || !f.upstream.judged {
		return 2, true, errors.New("a piped check has no pipeline to judge")
	}
	output := judged.output(f.io.streams.Output)
	shown, _ := f.io.streams.Output.(SourceMappingRecorder)
	lines := NewInputProjection(ctx, f.io.streams.Input, f.e.ports.Memory)
	defer lines.Close()
	var read int64
	buffer := make([]byte, 32<<10)
	for {
		n, err := readContext(ctx, f.io.streams.Input, buffer)
		if n > 0 {
			taken, start, writeErr := output.pass(buffer[:n])
			if writeErr != nil {
				return 1, true, writeErr
			}
			lines.Copied(read, start, int64(taken))
			read += int64(n)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A stage that ended early says so itself; its result is the answer.
			if !errors.Is(err, ErrStageIncomplete) {
				return 1, true, err
			}
			break
		}
	}
	unblock, err := f.wait.Block(ctx, WaitState{})
	if err != nil {
		return 1, true, err
	}
	defer unblock()
	status, stopped, err := f.upstream.settle(ctx)
	endReading(ctx, f.upstream.reading)
	return status, stopped, errors.Join(err, lines.Record(shown))
}

// runText runs the check's own command text as a program of its own: from
// the program's starting folder and variables, with this statement's prefix
// assignments and output.
func (v verifyCommand) runText(ctx context.Context, run *childRun, judged *CheckRun, work *judgedWork) (status int, stopped bool, err error) {
	f, s := v.frame, v.statement
	f.e.pristineMu.Lock()
	g, release, err := f.e.pristine.isolate(ctx, f.state.latch)
	f.e.pristineMu.Unlock()
	if err != nil {
		return 1, true, f.stateRefusal(ctx, s.SyntaxLocation, err)
	}
	defer release()
	for name, value := range f.prefix {
		if err := errors.Join(value.apply(ctx, g.state.vars, name, false), g.state.vars.Export(ctx, name)); err != nil {
			return 1, true, f.stateRefusal(ctx, s.SyntaxLocation, err)
		}
	}
	scope := &checkScope{}
	if !f.failureHandled {
		scope.parent = f.check
	}
	g.wait, g.starts, g.start, g.times, g.functions = f.wait, f.starts, f.start, f.times, f.functions
	g.sources, g.parent, g.check = f.sources, run.inv, scope
	g.judged, g.work = true, work
	g.io = descriptorFrame{streams: f.io.streams, wait: f.io.wait}
	g.io.setStdin(NullInput())
	g.io.setWriter(1, judged.output(f.io.streams.Output).writer(ctx, f.e.ports.Memory))
	ctx = judgedContext(ctx, judged.Reading)
	_, err = g.sourceText(ctx, run, s, checkUnit(judged.Check.Text), judged.Check.Text, CheckCommand)
	if trapErr := runExitTrap(ctx, g, err); trapErr != nil && err == nil {
		err = trapErr
	}
	status = g.state.control.Status()
	if failed := scope.failure(); status == 0 {
		status = failed
	}
	_, stopped = g.state.latch.Stop()
	return status, stopped || err != nil, err
}

// checkUnit names the source unit that holds a check's own text.
func checkUnit(text string) string {
	sum := sha256.Sum256([]byte(text))
	return CheckCommand + ":" + hex.EncodeToString(sum[:])
}
