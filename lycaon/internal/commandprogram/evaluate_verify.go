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
	return status, stageErr != nil || settleErr != nil || !out.Complete, nil
}

// lastingWriter keeps accepting output after its reader stops, so a later
// stage that needs no more input cannot end or change a check.
type lastingWriter struct {
	mu     sync.Mutex
	w      io.Writer
	closed bool
}

func (l *lastingWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return len(p), nil
	}
	n, err := l.w.Write(p)
	if errors.Is(err, ErrConsumerClosed) {
		l.closed = true
		return len(p), nil
	}
	return n, err
}

func (c *Check) output(w io.Writer) io.Writer {
	lasting := &lastingWriter{w: w}
	if c.Output == nil {
		return lasting
	}
	return io.MultiWriter(lasting, c.Output)
}

// verify judges the stages before it, the text it was given to run, or an
// observation the host makes. Its status is the check's.
func (f *frame) verify(ctx context.Context, s commandsurface.Statement, fields Fields) error {
	check := f.e.ports.Checks.at(f.parent.SourceUnitID, s.ID)
	if check == nil {
		if spec, ok, err := ResolveCommand(fields); err == nil && ok {
			if bound, err := f.e.ports.Binder.Bind(spec, fields); err == nil && bound.Help {
				return f.inProcess(ctx, s, spec.Name, func(context.Context, toolcontract.OperationInvocation) (toolcontract.ProducerResult, error) {
					return WriteCatalogHelp(spec, f.io.streams.Output)
				})
			}
		}
		return f.refuse(s.SyntaxLocation, policycode.CommandSyntaxUnsupported, "verify written out in the submitted command", nil)
	}
	run, err := f.beginRecorded(ctx, s.SyntaxLocation, CheckCommand)
	if err != nil {
		return err
	}
	defer run.close(ctx)
	if !check.Runs() {
		result, err := f.observeCheck(ctx, check)
		return f.settle(ctx, run, CallOutcome{Producer: result}, err)
	}
	judged := f.e.ports.Checks.begin(check, f.state.directory)
	var status int
	var stopped bool
	if check.Piped {
		status, stopped, err = f.verifyUpstream(ctx, check)
	} else {
		judged.directory = f.e.pristine.state.directory
		status, stopped, err = f.verifyText(ctx, run, s, check)
	}
	stopped = stopped || err != nil
	if stopped && status == 0 {
		status = 1
	}
	f.e.ports.Checks.settle(judged, status, stopped)
	result := ordinaryResult(status)
	if stop, ok := f.state.latch.Stop(); ok {
		result = stop.Result
	} else if err != nil {
		result = ownerResult(err)
	}
	return f.settle(ctx, run, CallOutcome{Producer: result}, err)
}

func (f *frame) observeCheck(ctx context.Context, check *Check) (toolcontract.ProducerResult, error) {
	observed, err := check.Observe(ctx)
	if err != nil {
		var coded interface{ PolicyCode() policycode.Code }
		if ctx.Err() != nil || errors.As(err, &coded) {
			return ownerResult(err), err
		}
		_, err = fmt.Fprintf(f.io.streams.Error, "verify: %s\n", err)
		return ordinaryResult(1), err
	}
	if _, err := io.WriteString(f.io.streams.Output, observed.Text+"\n"); err != nil {
		return ownerResult(err), err
	}
	if observed.Passed {
		return ordinaryResult(0), nil
	}
	return ordinaryResult(1), nil
}

func (f *frame) verifyUpstream(ctx context.Context, check *Check) (int, bool, error) {
	if f.upstream == nil {
		return 2, true, errors.New("a piped check has no pipeline to judge")
	}
	output := check.output(f.io.streams.Output)
	buffer := make([]byte, 32<<10)
	for {
		n, err := readContext(ctx, f.io.streams.Input, buffer)
		if n > 0 {
			if _, writeErr := output.Write(buffer[:n]); writeErr != nil {
				return 1, true, writeErr
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// A stage that ended early says so itself; its result is the answer.
			if !errors.Is(err, errStageIncomplete) {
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
	return f.upstream.settle(ctx)
}

// verifyText runs the check's own command text as a program of its own: from
// the program's starting folder and variables, with this statement's prefix
// assignments and output.
func (f *frame) verifyText(ctx context.Context, run *childRun, s commandsurface.Statement, check *Check) (status int, stopped bool, err error) {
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
	g.io = descriptorFrame{streams: f.io.streams, wait: f.io.wait}
	g.io.setStdin(NullInput())
	g.io.setWriter(1, check.output(f.io.streams.Output))
	_, err = g.sourceText(ctx, run, s, CheckUnit(check), check.Text, CheckCommand)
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

// CheckUnit names the source unit that holds the checked commands: the
// submitted one for a piped check, and otherwise the check's own text.
func CheckUnit(check *Check) string {
	if check.Piped {
		return submittedUnit
	}
	sum := sha256.Sum256([]byte(check.Text))
	return CheckCommand + ":" + hex.EncodeToString(sum[:])
}
