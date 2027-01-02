package command

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// sleepOperation waits for the sum of its bound durations. A sleep that reaches
// the session's limit ends with status 124, as a wait does.
func sleepOperation(spec toolcontract.CommandSpecification, maxSleep func(context.Context) time.Duration) NativeOperation {
	return preparedHostBuiltin(spec, func(request commandprogram.OperationRequest, bound commandprogram.BoundArgv) (hostedBody, error) {
		operands := bound.Operands().Values()
		if len(operands) == 0 {
			return nil, projectpaths.RefuseArguments(spec.Name, spec.Argv)
		}
		var total time.Duration
		for _, operand := range operands {
			duration, ok := commandprogram.ParseDuration(operand)
			if !ok {
				return nil, projectpaths.RefuseOperandEarly(spec.Name, spec.Argv, operand, "a duration such as 5, 0.5, 2m or 1h")
			}
			if duration > time.Duration(1<<63-1)-total {
				return nil, projectpaths.RefuseOperandEarly(spec.Name, spec.Argv, operand, "a shorter duration")
			}
			total += duration
		}
		statement := strings.Join(request.Argv.Values(), " ")
		return func(ctx context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			effective, capped := total, false
			if maxSleep != nil {
				if limit := maxSleep(ctx); limit > 0 && total > limit {
					effective, capped = limit, true
				}
			}
			until := request.Wait.Now().Add(effective)
			if capped {
				defer request.HoldCutSleep(until)()
			} else {
				defer request.HoldDuration(bound.Operands(), func() time.Time { return until }, "s")()
			}
			if err := request.Wait.Until(ctx, until, statement); err != nil {
				if reject := toolrejection.AsToolReject(err); reject != nil {
					return refusedResult(reject.Code), err
				}
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, StopCode: policycode.ToolOwnerInterrupted, EffectCertainty: toolcontract.EffectNone}, err
			}
			if capped {
				return readResult(watchcommand.Capped(streams, effective)), nil
			}
			return readResult(0), nil
		}, nil
	})
}
