package command

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// stopTarget is one program kill or pkill stops. Its words are resolved once,
// before review: the card names this target and the stop acts on it, whatever
// the words would name by then.
type stopTarget struct {
	// handle is set for a job; process for a descendant of one.
	handle  string
	process hostprocess.Process
	line    string
}

// stopPlan is a bound kill or pkill. ended names the targets that had already
// ended when their words were resolved.
type stopPlan struct {
	signal  string
	targets []stopTarget
	ended   []string
}

func (p stopPlan) reviewed() []commandprogram.StopTarget {
	out := make([]commandprogram.StopTarget, len(p.targets))
	for i, target := range p.targets {
		out[i] = commandprogram.StopTarget{Handle: target.handle, PID: target.process.PID, Instance: target.process.Instance, CommandLine: target.line}
	}
	return out
}

func stopOperation(jobs *SessionJobs, spec toolcontract.CommandSpecification, plan func(context.Context, commandprogram.BoundArgv) (stopPlan, error)) NativeOperation {
	return NativeOperation{Prepare: func(ctx context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (NativePrepared, error) {
		bound, err := (commandprogram.CatalogBinder{}).Bind(spec, request.Argv)
		if err != nil {
			return NativePrepared{}, argvRejection(spec, err)
		}
		stop, err := plan(ctx, bound)
		if err != nil {
			return NativePrepared{}, err
		}
		review := bound.Review(spec.Name)
		review.StopTargets = stop.reviewed()
		return NativePrepared{Review: review, BoundOnce: true, Invoke: func(ctx context.Context, tc tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			return jobs.stop(ctx, spec.Name, stop, streams, tc.Effects.Out)
		}}, nil
	}}
}

func killOperation(jobs *SessionJobs, spec toolcontract.CommandSpecification) NativeOperation {
	return stopOperation(jobs, spec, func(ctx context.Context, bound commandprogram.BoundArgv) (stopPlan, error) {
		plan := stopPlan{signal: "TERM"}
		if option, ok := bound.Last("-s"); ok {
			plan.signal = option.Values[0].Value
		}
		words := bound.Operands().Values()
		if len(words) == 0 {
			return stopPlan{}, projectpaths.RefuseArguments(spec.Name, spec.Argv)
		}
		if _, _, ok := jobSignal(plan.signal); !ok {
			return stopPlan{}, refuseSignal(spec.Name, spec.Argv, plan.signal)
		}
		for _, word := range words {
			target, running, err := jobs.stopTarget(ctx, word)
			switch {
			case err != nil:
				return stopPlan{}, err
			case !running:
				plan.ended = append(plan.ended, target.line)
			case !slices.Contains(plan.targets, target):
				plan.targets = append(plan.targets, target)
			}
		}
		return plan, nil
	})
}

func pkillOperation(jobs *SessionJobs, spec toolcontract.CommandSpecification) NativeOperation {
	return stopOperation(jobs, spec, func(ctx context.Context, bound commandprogram.BoundArgv) (stopPlan, error) {
		pattern, err := processPattern(spec, bound)
		if err != nil {
			return stopPlan{}, err
		}
		plan := stopPlan{signal: "TERM"}
		if option, ok := bound.Last("-s"); ok && len(option.Values) > 0 {
			plan.signal = strings.TrimPrefix(strings.ToUpper(option.Values[0].Value), "SIG")
		}
		if _, _, ok := jobSignal(plan.signal); !ok {
			return stopPlan{}, refuseSignal(spec.Name, spec.Argv, plan.signal)
		}
		matches, err := matchProcessCandidates(ctx, jobs, pattern, len(bound.Options("-f")) > 0)
		if err != nil {
			return stopPlan{}, err
		}
		newest, oldest := len(bound.Options("-n")) > 0, len(bound.Options("-o")) > 0
		if newest || oldest {
			matches = selectProcessAge(matches, newest)
		}
		// Jobs first: stopping one ends its descendants, which then need no
		// signal of their own.
		stopped := map[int]bool{}
		for _, m := range matches {
			if m.job {
				plan.targets = append(plan.targets, stopTarget{handle: m.handle, line: jobs.line(m.handle, m.cmd)})
				stopped[m.process.PID] = m.process.PID > 0
			}
		}
		for _, m := range matches {
			if !m.job && !underStoppedJob(m, stopped) {
				plan.targets = append(plan.targets, stopTarget{process: m.process, line: m.cmd})
			}
		}
		return plan, nil
	})
}

// line is how a job is named: the statement that started it, or other where the
// job has none.
func (j *SessionJobs) line(handle, other string) string {
	line, _ := j.Registry.CommandLine(j.SessionID, handle)
	return cmp.Or(line, other)
}

// stopTarget resolves one word of kill to the program it names now. A job
// that has ended reports running false.
func (j *SessionJobs) stopTarget(ctx context.Context, word string) (target stopTarget, running bool, err error) {
	handle, err := j.Resolve(word)
	if err == nil {
		_, running = j.Registry.State(j.SessionID, handle)
		return stopTarget{handle: handle, line: j.line(handle, word)}, running, nil
	}
	pid, convErr := strconv.Atoi(word)
	if convErr != nil || pid <= 0 {
		return stopTarget{}, false, err
	}
	statuses, listErr := j.List(ctx)
	if listErr != nil {
		return stopTarget{}, false, listErr
	}
	own, listErr := sessionProcesses(ctx, j, statuses)
	if listErr != nil {
		return stopTarget{}, false, listErr
	}
	for _, proc := range own {
		if proc.PID == pid && pid != os.Getpid() {
			return stopTarget{process: proc.Process, line: proc.Command}, true, nil
		}
	}
	if pid == os.Getpid() || hostprocess.ProcessExists(pid) {
		return stopTarget{}, false, processNotOwned("kill", word)
	}
	return stopTarget{}, false, err
}

// errTargetEnded is a target that ended before its signal arrived.
var errTargetEnded = errors.New("the program ended before it was signaled")

// stop signals exactly the plan's targets. One that has ended is reported and
// stops nothing else; as in a shell, the status is 0 when any was signaled.
// The effect is the signal, so it is complete once every target has it.
func (j *SessionJobs) stop(ctx context.Context, command string, plan stopPlan, streams commandprogram.Streams, out *tools.ToolInvocationOut) (toolcontract.ProducerResult, error) {
	ended, signaled := slices.Clone(plan.ended), false
	for _, target := range plan.targets {
		err := j.signalTarget(ctx, command, target, plan.signal, signaled)
		if errors.Is(err, errTargetEnded) {
			ended = append(ended, target.line)
			continue
		}
		if err != nil {
			result := ownerFailure(err)
			if signaled {
				result.EffectCertainty = toolcontract.EffectAttempted
			}
			return result, err
		}
		signaled = true
		_, name, _ := jobSignal(plan.signal)
		out.WithLock(func(out *tools.ToolInvocationOut) {
			out.Command.Signaled = append(out.Command.Signaled, tools.SignaledProgram{
				Handle: target.handle, PID: target.process.PID, Command: target.line, Signal: name,
			})
		})
	}
	for _, line := range ended {
		if _, err := fmt.Fprintf(nonNilWriter(streams.Error), "%s: %s: no longer running\n", command, line); err != nil && !signaled {
			return readFailure(err), err
		}
	}
	if !signaled {
		return readResult(1), nil
	}
	return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectCompleted}, nil
}

// signalTarget accepts the catalog's TERM/INT/KILL. A job's signal requests
// the job's stop; a process descended from a job is signaled itself, by its
// kernel instance. Acknowledgement is not proof of exit.
func (j *SessionJobs) signalTarget(ctx context.Context, command string, target stopTarget, signal string, afterStop bool) error {
	status, name, ok := jobSignal(signal)
	if !ok {
		return refuseSignal(command, "", signal)
	}
	if target.handle == "" {
		err := hostprocess.New().Signal(ctx, j.SessionID, target.process, name)
		switch {
		case err == nil || ctx.Err() != nil:
			return err
		case !hostprocess.IsCurrent(target.process), afterStop && errors.Is(err, hostprocess.ErrNotOwned):
			// Stopping its job takes a process out of the session.
			return errTargetEnded
		case errors.Is(err, hostprocess.ErrNotOwned):
			return processNotOwned(command, strconv.Itoa(target.process.PID))
		}
		return err
	}
	if _, running := j.Registry.State(j.SessionID, target.handle); !running {
		return errTargetEnded
	}
	j.mu.Lock()
	if job := j.started[target.handle]; job != nil {
		job.signal = status
	}
	j.mu.Unlock()
	_, err := j.Registry.Lifecycle.Stop(j.SessionID, target.handle, bgprocess.TerminationStoppedByAgent)
	if errors.Is(err, bgprocess.ErrProcessNotFound) {
		return errTargetEnded
	}
	return err
}
