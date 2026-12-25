package command

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// sessionOutputResources is session output-lifetime accounting: retained
// state and codec memory beside a spill quota from the catalog.
type sessionOutputResources struct {
	*toolcontract.ProgramMemory
	mu           sync.Mutex
	spill, limit int64
}

func (s *sessionOutputResources) ReserveProgramState(ctx context.Context, n int64) (func(), error) {
	release, err := s.ProgramMemory.ReserveProgramState(ctx, n)
	var limit *toolcontract.ProgramMemoryLimitError
	if errors.As(err, &limit) {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountSessionState), Maximum: limit.Maximum, Observed: limit.Observed}
	}
	return release, err
}

func (s *sessionOutputResources) ReserveSpill(ctx context.Context, n int64) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n < 0 || n > s.limit-s.spill {
		return nil, &toolcontract.ProgramMemoryLimitError{LimitID: toolcontract.MemoryAccountLimitID(toolcontract.MemoryAccountSessionSpill), Maximum: s.limit, Observed: s.spill + n}
	}
	s.spill += n
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			s.spill -= n
			s.mu.Unlock()
		})
	}, nil
}

// sessionResources is one session's output-lifetime account; sessions never
// share a quota, so one session's retained output cannot starve another.
func (r *ProgramRuntime) sessionResources(sessionID string) *sessionOutputResources {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionResourcesLocked(sessionID)
}

func (r *ProgramRuntime) sessionResourcesLocked(sessionID string) *sessionOutputResources {
	if resources, ok := r.resources[sessionID]; ok {
		return resources
	}
	if r.resources == nil {
		r.resources = map[string]*sessionOutputResources{}
	}
	resources := newSessionOutputResources()
	r.resources[sessionID] = resources
	return resources
}

// newSessionOutputResources sizes a session's output account from the
// catalog's session memory limits. A catalog without them admits nothing.
func newSessionOutputResources() *sessionOutputResources {
	resources := &sessionOutputResources{}
	limits, err := toolcontract.CatalogProgramMemoryLimits()
	catalog, catalogErr := toolcontract.ReadOnlyLanguageV1()
	if err != nil || catalogErr != nil {
		return resources
	}
	accounts := toolcontract.MemoryAccountLimits(catalog.Language.Limits)
	spill, state := accounts[toolcontract.MemoryAccountSessionSpill], accounts[toolcontract.MemoryAccountSessionState]
	resources.limit = spill.Maximum
	// A spill read's decoder scratch, its screening window and one program's
	// working storage can be held at once by the session's output lifetime.
	limits.Working *= 3
	// Durable output handles outlive one program, so they charge the session
	// state account rather than the settled program's.
	limits.State = state.Maximum
	resources.ProgramMemory, _ = toolcontract.NewProgramMemory(limits)
	return resources
}

// jobBuiltin is a host builtin over the session's job registry.
type jobBuiltin func(context.Context, commandprogram.OperationRequest, commandprogram.Streams) (toolcontract.ProducerResult, error)

func (f jobBuiltin) Invoke(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	return f(ctx, request, streams)
}

type hostedBody func(context.Context, commandprogram.Streams) (toolcontract.ProducerResult, error)

// preparedHostBuiltin binds inputs before the host records an owner start.
func preparedHostBuiltin(spec toolcontract.CommandSpecification, prepare func(commandprogram.OperationRequest, commandprogram.BoundArgv) (hostedBody, error)) NativeOperation {
	return NativeOperation{Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, request commandprogram.OperationRequest) (NativePrepared, error) {
		bound, err := (commandprogram.CatalogBinder{}).Bind(spec, request.Argv)
		if err != nil {
			return NativePrepared{}, argvRejection(spec, err)
		}
		body, err := prepare(request, bound)
		if err != nil {
			return NativePrepared{}, err
		}
		return NativePrepared{Review: bound.Review(spec.Name), Invoke: func(ctx context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			return body(ctx, streams)
		}}, nil
	}}
}

// jobBuiltins list and wait on session jobs, processes, and watch subscriptions.
func jobBuiltins(jobs *SessionJobs, commands map[string]toolcontract.CommandSpecification, watches watchcommand.Builtins, maxSleep func(context.Context) time.Duration) map[string]commandprogram.OperationDispatcher {
	listJobs := jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		bound, err := (commandprogram.CatalogBinder{}).Bind(commands["jobs"], request.Argv)
		if err != nil {
			return refusedResult(policycode.CommandOperandInvalid), argvRejection(commands["jobs"], err)
		}
		statuses, err := jobs.List(ctx)
		if err != nil {
			return ownerFailure(err), err
		}
		var targets []string
		for _, op := range bound.Operands() {
			targets = append(targets, op.Value)
		}
		if len(targets) > 0 {
			wanted := map[string]bool{}
			for _, target := range targets {
				handle, resolveErr := jobs.Resolve(target)
				if resolveErr != nil {
					_, _ = fmt.Fprintf(nonNilWriter(streams.Error), "jobs: %s: session-owned background jobs only (no session job %s)\n", target, target)
					continue
				}
				wanted[handle] = true
			}
			filtered := statuses[:0]
			for _, job := range statuses {
				if wanted[job.Handle] {
					filtered = append(filtered, job)
				}
			}
			statuses = filtered
		}
		showCmd := len(bound.Options("-l")) > 0
		var out strings.Builder
		for _, job := range statuses {
			if showCmd && job.CommandLine != "" {
				fmt.Fprintf(&out, "[%d] %d running %s\n", jobs.Number(job.Handle), jobs.publicID(job.Handle), job.CommandLine)
			} else {
				fmt.Fprintf(&out, "[%d] %d running\n", jobs.Number(job.Handle), jobs.publicID(job.Handle))
			}
		}
		if _, err := fmt.Fprint(nonNilWriter(streams.Output), out.String()); err != nil {
			return readFailure(err), err
		}
		return readResult(0), nil
	})
	return map[string]commandprogram.OperationDispatcher{
		"jobs":      listJobs,
		"ps":        psBuiltin(jobs, commands["ps"]),
		"wait":      waitBuiltin(jobs, watches, maxSleep),
		"subscribe": subscribeBuiltin(watches),
	}
}

func killOperation(jobs *SessionJobs, spec toolcontract.CommandSpecification) NativeOperation {
	return preparedHostBuiltin(spec, func(_ commandprogram.OperationRequest, bound commandprogram.BoundArgv) (hostedBody, error) {
		signal := "TERM"
		if option, ok := bound.Last("-s"); ok {
			signal = option.Values[0].Value
		}
		targets := bound.Operands().Values()
		if len(targets) == 0 {
			return nil, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "kill", "reason": "requires a session job"})
		}
		if _, _, err := jobSignal(signal); err != nil {
			toolrejection.AsToolReject(err).Data["command"] = spec.Name
			return nil, err
		}
		return func(ctx context.Context, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			for _, handle := range targets {
				if err := jobs.Signal(ctx, handle, signal); err != nil {
					if reject := toolrejection.AsToolReject(err); reject != nil && reject.Data != nil {
						reject.Data["command"] = "kill"
					}
					return ownerFailure(err), err
				}
			}
			return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectAttempted}, nil
		}, nil
	})
}

func readResult(status int) toolcontract.ProducerResult {
	return toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: status == 0, EffectCertainty: toolcontract.EffectNone}
}

// readFailure is a read-only builtin whose output could not be written: it
// changed nothing, so a reader that finished first settles it as a closed pipe.
func readFailure(err error) toolcontract.ProducerResult {
	result := ownerFailure(err)
	result.EffectCertainty = toolcontract.EffectNone
	return result
}

// argvRejection projects a binder refusal with its exact word span. A typed
// host refusal an owner raised while binding (a path outside every folder, a
// folder no longer attached) keeps its own code and facts.
func argvRejection(spec toolcontract.CommandSpecification, cause error) error {
	cause = tools.CommandResourceRejection(cause)
	if owner := toolrejection.AsToolReject(cause); owner != nil && programResourceRefusal(owner) {
		if owner.Data == nil {
			owner.Data = map[string]any{}
		}
		if _, ok := owner.Data["command"]; !ok {
			owner.Data["command"] = spec.Name
		}
		return cause
	}
	code := policycode.CommandOperandInvalid
	data := map[string]any{"command": spec.Name, "expected_form": spec.Argv}
	var argvErr *commandprogram.ArgvError
	if reject := toolrejection.AsToolReject(cause); reject != nil && !errors.As(cause, &argvErr) {
		return reject
	}
	if errors.As(cause, &argvErr) {
		code = argvErr.Code
		data["word"], data["expected"] = argvErr.Word, argvErr.Expected
		data["source_start_byte"], data["source_end_byte"], data["source_line"], data["source_column"] = argvErr.Span.StartByte, argvErr.Span.EndByte, argvErr.Span.Line, argvErr.Span.Column
	} else if owner := toolrejection.AsToolReject(cause); owner != nil {
		// An owner's own operand rule keeps its code and facts.
		code = owner.Code
		for key, value := range owner.Data {
			data[key] = value
		}
	}
	return errors.Join(toolrejection.RejectInvalidArguments(code, data), cause)
}

// waitBuiltin waits for session jobs, or for what a watched query has to tell.
func waitBuiltin(jobs *SessionJobs, watches watchcommand.Builtins, maxSleep func(context.Context) time.Duration) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		var limit time.Duration
		if maxSleep != nil {
			limit = maxSleep(ctx)
		}
		waitForJobs := func(handles []string, next bool) (toolcontract.ProducerResult, error) {
			if limit <= 0 {
				return waitForSessionJobs(ctx, jobs, request, handles, next)
			}
			limited, release := request.Wait.Expire(ctx, request.Wait.Now().Add(limit), strings.Join(request.Argv.Values(), " "))
			result, err := waitForSessionJobs(limited, jobs, request, handles, next)
			if expired := release(); expired && err != nil && ctx.Err() == nil {
				return readResult(watchcommand.Capped(streams)), nil
			}
			return result, err
		}
		args := request.Argv.Values()[1:]
		parsed, refusal, parseErr := queryengine.ParseWaitArgs(args, watches.HasRecords(ctx))
		if refusal != nil {
			err := watchcommand.Refused(ctx, "wait", refusal, nil)
			return readFailure(err), err
		}
		if parseErr != nil {
			// An operand that is no query names a job. An option that wait does not
			// have names nothing.
			if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
				return waitForJobs(args, false)
			}
			return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": parseErr.Error()})
		}
		if parsed.Kind != queryengine.BuiltinBashJobWait {
			status, err := watches.Wait(ctx, parsed, request.Wait, limit, streams)
			if err != nil {
				return readFailure(err), err
			}
			return readResult(status), nil
		}
		if parsed.WaitVar != "" {
			return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
				"command": "wait",
				"option":  "-p",
				"reason":  "wait -p variable assignment is not supported in host command programs",
			})
		}
		return waitForJobs(parsed.JobIDs, parsed.WaitNext)
	})
}

func subscribeBuiltin(watches watchcommand.Builtins) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		if err := watches.Subscribe(ctx, request, streams); err != nil {
			// What failed may have been changed or started.
			return ownerFailure(err), err
		}
		return readResult(0), nil
	})
}

// waitForSessionJobs waits for the named jobs, or for all of the program's. With
// next it returns when the first of them ends.
func waitForSessionJobs(ctx context.Context, jobs *SessionJobs, request commandprogram.OperationRequest, handles []string, next bool) (toolcontract.ProducerResult, error) {
	if jobs == nil {
		return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": "session jobs unavailable"})
	}
	named := len(handles) > 0
	if !named {
		var err error
		handles, err = jobs.Unwaited(ctx)
		if err != nil {
			return ownerFailure(err), err
		}
	}
	exact := make([]string, len(handles))
	for i, reference := range handles {
		handle, err := jobs.Resolve(reference)
		if err != nil {
			return ownerFailure(err), err
		}
		exact[i] = handle
	}
	statement := strings.Join(request.Argv.Values(), " ")
	waitFor := func(ctx context.Context, handle string) (toolcontract.ProducerResult, error) {
		result, err := jobs.Wait(ctx, handle, request.Wait, statement)
		if err != nil {
			if reject := toolrejection.AsToolReject(err); reject != nil && reject.Data != nil {
				reject.Data["command"] = "wait"
			}
			return ownerFailure(err), err
		}
		return readResult(result.Status), nil
	}
	if next {
		return waitForFirst(ctx, exact, waitFor)
	}
	last := readResult(0)
	for _, handle := range exact {
		result, err := waitFor(ctx, handle)
		if err != nil {
			return result, err
		}
		// Only a named job's status is reported; a bare wait is status 0 unless a
		// job's refusal or host failure returned above.
		if named {
			last = result
		}
	}
	return last, nil
}

// waitForFirst returns what the first job that ends returns, or status 127 when
// there is no job.
func waitForFirst(ctx context.Context, handles []string, waitFor func(context.Context, string) (toolcontract.ProducerResult, error)) (toolcontract.ProducerResult, error) {
	if len(handles) == 0 {
		return readResult(127), nil
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type outcome struct {
		result toolcontract.ProducerResult
		err    error
	}
	ended := make(chan outcome, len(handles))
	for _, handle := range handles {
		go func() {
			result, err := waitFor(ctx, handle)
			ended <- outcome{result, err}
		}()
	}
	first := <-ended
	return first.result, first.err
}
