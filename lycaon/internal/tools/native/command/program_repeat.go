package command

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch/commandrun"
	"github.com/lycaon/lycaon/pkg/api"
)

// Repeater runs watched commands again, as programs that nobody started.
type Repeater struct {
	Programs *ProgramRuntime
}

// Run runs a watched command once more: it asks nobody, may only read, and
// keeps of its output only the digests under key. ctx learns of every path it
// reads.
func (r Repeater) Run(ctx context.Context, key []byte, command, cwd string, tc tools.ToolContext) commandrun.Ran {
	wanted := make(chan struct{}, 1)
	ctx = hitl.WithoutAsking(ctx, func() {
		select {
		case wanted <- struct{}{}:
		default:
		}
	})
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := r.Programs.clock().AfterFunc(toolcontract.ProgramInlineWait, func() { cancel(context.DeadlineExceeded) })
	defer stop()
	ran, err := r.repeat(ctx, key, command, cwd, tc)
	if len(wanted) > 0 {
		return commandrun.Ran{Outcome: commandrun.OutcomeCeiling}
	}
	if err == nil {
		return ran
	}
	outcome := repeatOutcome(ctx, err)
	if outcome == commandrun.OutcomeHostError {
		slog.ErrorContext(ctx, "a watched command could not run", "session_id", tc.Identity.SessionID, "error", err)
	}
	return commandrun.Ran{Outcome: outcome}
}

func (r Repeater) repeat(ctx context.Context, key []byte, command, cwd string, tc tools.ToolContext) (ran commandrun.Ran, err error) {
	args := map[string]any{"command": command}
	if cwd != "" {
		args["cwd"] = cwd
	}
	tc, settle, err := r.beginRepeat(ctx, args, tc)
	if err != nil {
		return ran, err
	}
	defer func() { err = errors.Join(err, settle(err)) }()
	e, err := r.Programs.begin(ctx, "command", args, tc, true)
	if err != nil {
		return ran, err
	}
	defer e.release()
	defer e.call.end()
	defer e.call.detach()
	evaluated, result, err := r.Programs.evaluate(e)
	if err := r.settleRepeat(e, result, evaluated); err != nil {
		return ran, err
	}
	if rejected := e.dispatcher.firstRejection(); rejected != nil {
		return ran, errors.Join(err, rejected.cause)
	}
	if err != nil {
		return ran, err
	}
	if stop := evaluated.Stop; stop != nil {
		return ran, repeatStop(stop)
	}
	digests, err := repeatDigests(key, e)
	if err != nil {
		return ran, err
	}
	digests.ExitStatus = result.Status
	return commandrun.Ran{Outcome: commandrun.OutcomeCompleted, Result: digests}, nil
}

// beginRepeat opens the receipt that the run's program belongs to.
func (r Repeater) beginRepeat(ctx context.Context, args map[string]any, tc tools.ToolContext) (tools.ToolContext, func(error) error, error) {
	contract, _ := toolcontract.Lookup("command")
	argsDigest, err := invocation.ArgsDigest(args)
	if err != nil {
		return tc, nil, err
	}
	tc.Identity.ToolCallID, tc.Identity.MessageID = uuid.NewString(), ""
	receipt, err := r.Programs.Recorder.Begin(ctx, invocation.Start{
		ProjectID: tc.Identity.ProjectID, SessionID: tc.Identity.SessionID, ToolCallID: tc.Identity.ToolCallID,
		ToolName: "command", Args: args, Contract: contract,
	})
	if err != nil {
		return tc, nil, err
	}
	tc.Invocation = tools.Invocation{
		ID: receipt.ID, ProjectID: tc.Identity.ProjectID, SessionID: tc.Identity.SessionID,
		ToolCallID: tc.Identity.ToolCallID, ToolName: "command",
		ArgsDigest: argsDigest, ContractDigest: contract.Digest(), Contract: contract,
	}
	// A run nobody started is no sign that anyone uses the checkout.
	tc.Source.CheckoutUsage = nil
	return tc, func(cause error) error {
		settlement := invocation.Settlement{Status: api.InvocationStatusCompleted, Invoked: true, EvidenceKind: "observation"}
		if ctx.Err() != nil {
			settlement.Status, settlement.EvidenceKind = api.InvocationStatusInterrupted, "interrupted"
			settlement.Failure = &api.InvocationFailure{Code: policycode.ToolOwnerInterrupted.String(), Class: "interrupted"}
		} else if cause != nil {
			settlement.Status, settlement.EvidenceKind = api.InvocationStatusError, "error"
			settlement.Failure = &api.InvocationFailure{Code: policycode.ToolOwnerFailed.String(), Class: "execution_error"}
			if reject := toolrejection.AsToolReject(cause); reject != nil {
				settlement.Failure.Code = reject.Code.String()
			}
		}
		_, err := r.Programs.Recorder.Settle(context.WithoutCancel(ctx), receipt.ID, settlement)
		return err
	}, nil
}

// settleRepeat ends the jobs the command left, because nobody could take them
// up, and records the program's end.
func (r Repeater) settleRepeat(e *programEvaluation, result toolcontract.ProducerResult, evaluated commandprogram.ProgramOutcome) error {
	program := e.run.root.Identity.ProgramID
	settled := make(chan error, 1)
	r.Programs.Supervisor.AfterJobs(program, func(stopped bool) {
		_, err := settleProgram(e.ctx, r.Programs.Recorder, e.run, result, evaluated, stopped)
		settled <- err
	})
	r.Programs.Supervisor.StopProgram(program, bgprocess.TerminationStoppedByAgent)
	return <-settled
}

func repeatDigests(key []byte, e *programEvaluation) (*commandrun.Result, error) {
	result := &commandrun.Result{}
	for _, output := range []struct {
		name   commandrun.Stream
		stream *programStream
		digest *string
	}{{commandrun.Stdout, e.stdout, &result.StdoutDigest}, {commandrun.Stderr, e.stderr, &result.StderrDigest}} {
		if output.stream.incomplete() {
			return nil, toolrejection.RejectInvalidArguments(policycode.CommandLimitExceeded, nil)
		}
		reader, size, err := output.stream.snapshotInput()
		if err != nil {
			return nil, fmt.Errorf("read watched output: %w", err)
		}
		if *output.digest, err = commandrun.Digest(key, output.name, reader, size); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func repeatStop(stop *commandprogram.HostStop) error {
	if !stop.Result.StopCode.IsZero() {
		return toolrejection.RejectInvalidArguments(stop.Result.StopCode, nil)
	}
	switch stop.Kind {
	case commandprogram.StopInterrupted:
		return ErrProgramInterrupted
	case commandprogram.StopAuthority:
		return toolrejection.RejectInvalidArguments(policycode.CommandEffectNotAllowed, nil)
	default:
		return fmt.Errorf("the command stopped at %s", stop.Kind)
	}
}

// repeatOutcome says how a run without a result ended. A failure that no
// refusal explains is the host's own.
func repeatOutcome(ctx context.Context, err error) commandrun.Outcome {
	if ctx.Err() != nil {
		if errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
			return commandrun.OutcomeResourceLimit
		}
		return commandrun.OutcomeCanceled
	}
	if errors.Is(err, ErrProgramStopped) || errors.Is(err, ErrProgramInterrupted) || errors.Is(err, errSupervisorLost) {
		return commandrun.OutcomeCanceled
	}
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return commandrun.OutcomeHostError
	}
	switch reject.Code {
	case policycode.CommandEffectNotAllowed, policycode.CoordinatorOrchestrateWriteDenied:
		return commandrun.OutcomeCeiling
	case policycode.CommandGlobBudgetExceeded, policycode.PythonWorkLimitExceeded, policycode.PythonMemoryLimitExceeded, policycode.PythonOutputLimitExceeded:
		return commandrun.OutcomeResourceLimit
	}
	if programResourceRefusal(reject) {
		return commandrun.OutcomeResourceLimit
	}
	return commandrun.OutcomeRefused
}
