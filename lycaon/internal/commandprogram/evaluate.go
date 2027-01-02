package commandprogram

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// EvaluationPorts are the owners one program evaluation reaches. Evaluate
// refuses before the first statement when the plan contains a construct whose
// port is absent; it never substitutes a shell or another owner.
type EvaluationPorts struct {
	// Invocation is the program's root execution; every child derives from it.
	Invocation  toolcontract.OperationInvocation
	Dispatch    Dispatch
	Binder      ArgvBinder
	Supervision ProgramSupervision
	// SecretMarks are the program's stand-ins for secret values; nil has none.
	SecretMarks *SecretMarks
	// SecretComparison compares texts that hold marks; nil refuses them.
	SecretComparison SecretComparison
	// Waits receives the program's wait states; nil reports none.
	Waits  ProgramWaits
	Memory *toolcontract.ProgramMemory
	// Executions records the executions the evaluator runs itself; dispatched
	// operations are recorded by their owners. Nil records none.
	Executions ExecutionRecorder
	Streams    Streams
	Refusals   RefusalWriter
	// Environment is the captured child environment; its entries start exported.
	Environment []string
	// SecretBindings maps the calling chat's resolvable secret variable names
	// to their managed reference tokens; entries start set and unexported.
	SecretBindings map[string]string
	// SecretBindingLoader lazily loads the per-program secret binding snapshot on
	// first lookup of an unassigned variable so secret-free programs incur zero
	// store reads or binding allocations.
	SecretBindingLoader func() (map[string]string, error)
	// CredentialEnvKey reports whether a prefix-assignment or KEY=VAL argument
	// name is a catalogued credential environment slot whose unset value must be
	// refused before dispatch.
	CredentialEnvKey func(string) bool
	// CredentialArgFlag reports whether a long flag name (without leading "--")
	// is a catalogued external credential CLI flag whose unset value must be
	// refused before dispatch.
	CredentialArgFlag func(string) bool
	// ScratchDir is the session scratch directory used for process-substitution files.
	ScratchDir string
	// Source is the submitted text, from which an interrupted program states how
	// to continue. Empty states nothing.
	Source string
	// Cwd is the working directory argument the call named, if any.
	Cwd string
	// Clock times time reports; nil is the system clock.
	Clock Clock
	// Checks are the program's verify commands, read before it began; nil when
	// it has none.
	Checks *Checks
	// ResourceLimits is the host's resource-limit owner; nil provides none.
	ResourceLimits ResourceLimits
}

// ProgramOutcome is the evaluated program's ordinary status plus the first host
// stop and the bounded trace of every executed child. It never rewrites a
// child owner's result; settlement and receipts stay with their owners.
type ProgramOutcome struct {
	Status     int
	Comparison bool
	Exited     bool
	Stop       *HostStop
	// TurnDecided states that the program ended at the statement that wrote the
	// record row which ends or parks the turn. That is no failure.
	TurnDecided bool
	Children    []ChildRecord
	Sources     []SourceRecord
	Jobs        []string
	// Starts is what the foreground began and left behind.
	Starts *StatementStarts
	// CPUTimeUnmeasured reports a time report that counted native
	// operations, whose processor time the host does not attribute, as zero.
	CPUTimeUnmeasured bool
	// Resume is set for an interrupted program.
	Resume *Resume
	// unrecordedLostFailure tracks unhandled nonzero exits of fast local-state
	// builtins (such as false or non-file test) that skip durable child rows.
	unrecordedLostFailure *atomic.Bool
}

// HasUnrecordedLostFailure reports whether any fast local-state builtin (one
// without a durable child execution row) ended nonzero without being handled
// by the program.
func (o ProgramOutcome) HasUnrecordedLostFailure() bool {
	return o.unrecordedLostFailure != nil && o.unrecordedLostFailure.Load()
}

// ChildRecord is one dynamic execution: a dispatched operation, an in-process
// builtin, a function call, a substitution, a redirection or a source unit.
// Diagnostic keeps the owner's error (including its rejection code) verbatim.
type ChildRecord struct {
	Identity     toolcontract.ExecutionIdentity
	SourceUnitID string
	Span         toolcontract.SourceSpan
	Command      string
	Executed     bool
	Result       toolcontract.ProducerResult
	Diagnostic   error
	// JobHandle is the registry handle of the job a trailing & statement started.
	JobHandle                string
	ConsumerClosedExecutions []string
	// FailureHandled reports that the program dealt with this execution's exit
	// status (condition, negation, or left side of && / ||).
	FailureHandled bool
}

// SourceRecord binds a reached source statement to its exact captured bytes.
type SourceRecord struct {
	ExecutionID string
	Pin         toolcontract.SourcePin
}

// Settlement projects the outcome onto the receipt owner's aggregate record.
func (o ProgramOutcome) Settlement(detailReference string) toolcontract.ProgramSettlement {
	status := o.Status
	settlement := toolcontract.ProgramSettlement{State: api.CommandProgramStateCompleted, Status: &status, DetailReference: detailReference}
	if o.Stop != nil {
		settlement.StopCode = o.Stop.Result.StopCode.String()
		switch o.Stop.Kind {
		case StopAuthority:
			settlement.State = api.CommandProgramStateRejected
		case StopInterrupted:
			settlement.State = api.CommandProgramStateInterrupted
		default:
			settlement.State = api.CommandProgramStateFailed
		}
	}
	return settlement
}

// EvaluationRefusal is a typed host refusal at a reached or statically present
// node. Effects settled before it remain recorded; nothing after it is admitted.
type EvaluationRefusal struct {
	SourceUnitID string
	Code         policycode.Code
	Node         commandsurface.SyntaxLocation
	Expected     string
	Cause        error
	// Command, Option and Form name a refused native form: the command, the
	// refused word and the command's supported form.
	Command, Option, Form string
	// PipeStarted reports that commands before the refused one in its pipeline
	// may have run.
	PipeStarted bool
}

func (e *EvaluationRefusal) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s at %d:%d: %s: %v", e.Code, e.Node.Span.Line, e.Node.Span.Column, e.Expected, e.Cause)
	}
	return fmt.Sprintf("%s at %d:%d: %s", e.Code, e.Node.Span.Line, e.Node.Span.Column, e.Expected)
}
func (e *EvaluationRefusal) Unwrap() error { return e.Cause }

// MachineErrorCode exposes the public rejection code for operation feedback.
func (e *EvaluationRefusal) MachineErrorCode() string { return e.Code.String() }

// PolicyCode returns the policy code the refusal raises.
func (e *EvaluationRefusal) PolicyCode() policycode.Code { return e.Code }

// Evaluate walks one validated plan under the host statement scheduler. All
// effects go through ports.Dispatch; status, host stops and resource ceilings
// follow the frozen catalog. Background jobs it starts keep running under
// ports.Supervision after it returns; no interpreter state survives otherwise.
func Evaluate(ctx context.Context, plan commandsurface.ProgramSnapshot, ports EvaluationPorts) (ProgramOutcome, error) {
	if err := ports.validate(plan); err != nil {
		return failedEntry(ports.Invocation, err), err
	}
	limits, err := catalogEvaluationLimits()
	if err != nil {
		return failedEntry(ports.Invocation, err), err
	}
	if err := preflight(plan.Statements, ports, ports.Dispatch.Files()); err != nil {
		return failedEntry(ports.Invocation, err), err
	}
	e := &evaluation{ports: ports, limits: limits, programName: plan.SourceName}
	ctx, cancelWait := context.WithCancelCause(ctx)
	defer cancelWait(nil)
	e.waits = newExecutionWaits(ctx, e.clock(), ports.Waits, cancelWait)
	root, release, err := e.rootFrame(ctx)
	if err != nil {
		return failedEntry(ports.Invocation, err), err
	}
	defer release()
	if len(ports.Checks.All()) > 0 {
		pristine, releasePristine, err := root.isolate(ctx, nil)
		if err != nil {
			return failedEntry(ports.Invocation, err), err
		}
		defer releasePristine()
		e.pristine = pristine
	}
	e.waits.cancel = func(cause error) {
		_ = root.state.latch.Record(root.parent.Identity.ExecutionID, ownerResult(cause), true)
		cancelWait(cause)
	}
	e.directory, root.resumable = root.state.directory, true
	if ports.Source != "" {
		e.waits.plan = func(held []*heldWords) ResumePlan { return e.planResume(ctx, root, plan, held) }
	}
	_, err = root.statements(ctx, plan.Statements)
	root.resumable = false
	resume := e.resume(ctx, root, plan)
	if trapErr := runExitTrap(ctx, root, err); trapErr != nil && err == nil {
		err = trapErr
	}
	e.waits.mu.Lock()
	waitErr := e.waits.err
	e.waits.mu.Unlock()
	if waitErr != nil {
		err = waitErr
	}
	outcome := e.outcome(root)
	outcome.Resume = resume
	var admission *AdmissionStoppedError
	if outcome.Stop != nil && outcome.Stop.Kind == StopTurnDecided && (err == nil || errors.As(err, &admission)) {
		outcome.Stop, outcome.TurnDecided, outcome.Status, err = nil, true, 0, nil
	}
	if err != nil && outcome.Stop == nil {
		failure := failedEntry(ports.Invocation, err)
		outcome.Status, outcome.Stop = failure.Status, failure.Stop
	}
	return outcome, root.state.latch.withRecordingError(err)
}

// sourced are the ports of a source unit the program brings in, which holds no
// verify command: what a program checks is settled before it runs.
func (p EvaluationPorts) sourced() EvaluationPorts {
	p.Checks = nil
	return p
}

func (p EvaluationPorts) validate(plan commandsurface.ProgramSnapshot) error {
	if p.Dispatch == nil || p.Binder == nil || p.Memory == nil {
		return fmt.Errorf("evaluation requires dispatch, argv binding and program memory")
	}
	if err := p.Invocation.Validate(); err != nil {
		return err
	}
	if p.Invocation.Kind != toolcontract.ProgramChildInvocation {
		return fmt.Errorf("evaluation requires a program execution invocation")
	}
	if plan.Version != toolcontract.LanguageVersion || plan.CatalogDigest != p.Invocation.CatalogDigest {
		return fmt.Errorf("plan does not match the invocation's frozen language catalog")
	}
	return nil
}
