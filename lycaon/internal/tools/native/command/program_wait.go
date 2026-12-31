package command

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// waitBuiltin waits for session jobs, or for what a watched query has to tell.
func waitBuiltin(jobs *SessionJobs, watches watchcommand.Builtins, maxSleep func(context.Context) time.Duration) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		var limit time.Duration
		if maxSleep != nil {
			limit = maxSleep(ctx)
		}
		waitForJobs := func(references []string, next bool) (toolcontract.ProducerResult, error) {
			if limit <= 0 {
				return waitForSessionJobs(ctx, jobs, request, references, next)
			}
			limited, release := request.Wait.Expire(ctx, request.Wait.Now().Add(limit), strings.Join(request.Argv.Values(), " "))
			result, err := waitForSessionJobs(limited, jobs, request, references, next)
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

// waitForSessionJobs waits for the named jobs, or for the ones this call
// started and has not waited for. With next it returns when the first ends.
func waitForSessionJobs(ctx context.Context, jobs *SessionJobs, request commandprogram.OperationRequest, references []string, next bool) (toolcontract.ProducerResult, error) {
	named := len(references) > 0
	exact := jobs.UnjoinedFromCall(ctx)
	if named {
		exact = make([]string, len(references))
		for i, reference := range references {
			handle, err := jobs.ResolveChild(ctx, reference)
			if err != nil {
				return ownerFailure(err), err
			}
			exact[i] = handle
		}
	}
	switch {
	case named:
		defer request.HoldJobs(request.Argv[len(request.Argv)-len(references):], exact)()
	case next && len(exact) > 0:
		// Argv holds only wait and its option.
		defer request.HoldJobs(request.Argv[1:2], []string{request.Argv[1].Value + " " + strings.Join(exact, " ")})()
	case len(exact) > 0:
		defer request.HoldBareWait(request.Argv[0], exact)()
	}
	statement := strings.Join(request.Argv.Values(), " ")
	waitFor := func(ctx context.Context, handle string) (toolcontract.ProducerResult, error) {
		result, err := jobs.Wait(ctx, handle, request.Wait, statement)
		if err == nil {
			return readResult(result.Status), nil
		}
		if !jobs.startedHere(ctx, handle) {
			err = placeRefusal(err, request.Invocation)
		}
		// A refused job's own outcome also covers a refusal of the evaluator,
		// which no command raised.
		if result.Terminal == toolcontract.ProducerRefused {
			return result, err
		}
		return ownerFailure(err), err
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
