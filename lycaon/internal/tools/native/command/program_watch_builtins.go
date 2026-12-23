package command

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// WatchWaitResult is the outcome of a blocking `wait <db> "<SELECT>"` or `wait <handle>`.
type WatchWaitResult struct {
	Status   int
	Capped   bool
	Envelope *queryengine.DeliveryEnvelope
	Output   string
}

// WatchSubscribeResult is the outcome of `subscribe <db> "<SELECT>"`.
type WatchSubscribeResult struct {
	Handle      string
	WaitCommand string
	State       queryengine.SubscriptionState
}

// WatchControlResult is the outcome of `subscribe --stop|--pause|--resume|--deliver <handle>`.
type WatchControlResult struct {
	Handle string
	Op     string
	State  string
}

// WatchBuiltinPort connects the command program's `wait` and `subscribe`
// builtins to the session's query subscription engine without duplicating
// engine or relation ownership.
type WatchBuiltinPort interface {
	HasRecordsDB(ctx context.Context) bool
	Preview(ctx context.Context, parsed queryengine.ParsedBuiltin) (queryengine.PreviewResult, error)
	WaitQuery(ctx context.Context, parsed queryengine.ParsedBuiltin, execWait *commandprogram.ExecutionWait, capDuration time.Duration) (WatchWaitResult, *sqlshape.Refusal, error)
	WaitHandle(ctx context.Context, handle string, execWait *commandprogram.ExecutionWait, capDuration time.Duration) (WatchWaitResult, error)
	Subscribe(ctx context.Context, parsed queryengine.ParsedBuiltin) (WatchSubscribeResult, *sqlshape.Refusal, error)
	SubscribeControl(ctx context.Context, parsed queryengine.ParsedBuiltin) (WatchControlResult, error)
}

// EngineWatchPort bridges WatchBuiltinPort onto the shared *queryengine.Engine
// and durable *queryengine.SQLDeliveryArbiter for one recipient session route.
// Handles are globally unique UUIDs bound to the recipient route (never
// per-port counters), and all wait/control operations recheck authority.
type EngineWatchPort struct {
	Engine      *queryengine.Engine
	Arbiter     *queryengine.SQLDeliveryArbiter
	Route       queryengine.RouteContext
	RouteFunc   func(ctx context.Context) (queryengine.RouteContext, error)
	RecordsDB   bool
	Destination string
}

var _ WatchBuiltinPort = (*EngineWatchPort)(nil)

func (p *EngineWatchPort) currentRoute(ctx context.Context) (queryengine.RouteContext, error) {
	if p.RouteFunc != nil {
		return p.RouteFunc(ctx)
	}
	return p.Route, nil
}

func (p *EngineWatchPort) HasRecordsDB(_ context.Context) bool { return p.RecordsDB }

func (p *EngineWatchPort) Preview(ctx context.Context, parsed queryengine.ParsedBuiltin) (queryengine.PreviewResult, error) {
	if p.Engine == nil {
		return queryengine.PreviewResult{}, errors.New("watch engine unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return queryengine.PreviewResult{}, err
	}
	req := analyzeReqFromParsed(parsed, p.Destination)
	return p.Engine.Preview(ctx, route, req)
}

func (p *EngineWatchPort) WaitQuery(ctx context.Context, parsed queryengine.ParsedBuiltin, execWait *commandprogram.ExecutionWait, capDuration time.Duration) (WatchWaitResult, *sqlshape.Refusal, error) {
	if p.Engine == nil || p.Arbiter == nil {
		return WatchWaitResult{}, nil, errors.New("watch engine or delivery arbiter unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return WatchWaitResult{}, nil, err
	}
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return WatchWaitResult{}, nil, queryengine.ErrAuthorityUnavailable
	}
	id := uuid.NewString()
	watchID := "wait_" + id
	handle := "w_" + id

	ch, unreg := p.Arbiter.RegisterWaiter(watchID)
	defer unreg()

	res, ref, err := p.Engine.Register(ctx, queryengine.RegisterInput{
		WatchID: watchID,
		Handle:  handle,
		Class:   queryengine.ClassAgent,
		Route:   route,
		Request: analyzeReqFromParsed(parsed, p.Destination),
		Repeat:  false,
	})
	if ref != nil || err != nil {
		return WatchWaitResult{}, ref, err
	}
	if res.Fire != nil {
		out, _ := formatEnvelopeOutput(*res.Fire)
		return WatchWaitResult{Status: 0, Envelope: res.Fire, Output: out}, nil, nil
	}

	return p.awaitDelivery(ctx, ch, watchID, "", execWait, capDuration, fmt.Sprintf("wait %q %q", parsed.Database, parsed.SQL))
}

func (p *EngineWatchPort) WaitHandle(ctx context.Context, handle string, execWait *commandprogram.ExecutionWait, capDuration time.Duration) (WatchWaitResult, error) {
	if p.Engine == nil || p.Arbiter == nil {
		return WatchWaitResult{}, errors.New("watch engine or delivery arbiter unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return WatchWaitResult{}, err
	}
	// Fail closed: handle MUST exist, belong to caller, and pass renewed authority.
	if _, err := p.Engine.AuthorizeHandle(ctx, route, handle); err != nil {
		return WatchWaitResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
			"command": "wait",
			"handle":  handle,
			"reason":  "subscription handle not found or not authorized",
		})
	}
	// Register concurrent waiter BEFORE claiming so a delivery arriving between
	// claim check and block is never missed and sibling waiters are never overwritten.
	ch, unreg := p.Arbiter.RegisterWaiter(handle)
	defer unreg()

	if env, ok, err := p.Arbiter.ClaimNextForHandle(ctx, handle, route); err != nil {
		return WatchWaitResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
			"command": "wait",
			"handle":  handle,
			"reason":  "subscription authority changed",
		})
	} else if ok {
		out, _ := formatEnvelopeOutput(env)
		return WatchWaitResult{Status: 0, Envelope: &env, Output: out}, nil
	}

	res, _, err := p.awaitDelivery(ctx, ch, "", handle, execWait, capDuration, "wait "+handle)
	return res, err
}

func (p *EngineWatchPort) awaitDelivery(
	ctx context.Context,
	ch <-chan queryengine.DeliveryEnvelope,
	cancelWatchID string,
	claimHandle string,
	execWait *commandprogram.ExecutionWait,
	capDuration time.Duration,
	statement string,
) (WatchWaitResult, *sqlshape.Refusal, error) {
	var capDone chan struct{}
	var unblock func()
	if capDuration > 0 {
		capDone = make(chan struct{})
		if execWait != nil {
			until := execWait.Now().Add(capDuration)
			var err error
			unblock, err = execWait.Block(ctx, commandprogram.WaitState{Until: until, Statement: statement})
			if err != nil {
				if cancelWatchID != "" {
					_ = p.Engine.Cancel(ctx, cancelWatchID)
				}
				return WatchWaitResult{}, nil, err
			}
			defer unblock()
			go func() {
				_ = execWait.Until(ctx, until, statement)
				close(capDone)
			}()
		} else {
			timer := time.NewTimer(capDuration)
			defer timer.Stop()
			go func() {
				select {
				case <-timer.C:
					close(capDone)
				case <-ctx.Done():
				}
			}()
		}
	} else if execWait != nil {
		var err error
		unblock, err = execWait.Block(ctx, commandprogram.WaitState{Statement: statement})
		if err != nil {
			if cancelWatchID != "" {
				_ = p.Engine.Cancel(ctx, cancelWatchID)
			}
			return WatchWaitResult{}, nil, err
		}
		defer unblock()
	}

	for {
		select {
		case env := <-ch:
			if claimHandle != "" {
				// Recheck current authority and atomically claim from durable ledger.
				route, rErr := p.currentRoute(ctx)
				if rErr != nil {
					return WatchWaitResult{}, nil, rErr
				}
				if _, aErr := p.Engine.AuthorizeHandle(ctx, route, claimHandle); aErr != nil {
					return WatchWaitResult{}, nil, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
						"command": "wait",
						"handle":  claimHandle,
						"reason":  "subscription authority revoked",
					})
				}
				claimed, ok, cErr := p.Arbiter.ClaimNextForHandle(ctx, claimHandle, route)
				if cErr != nil {
					return WatchWaitResult{}, nil, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
						"command": "wait",
						"handle":  claimHandle,
						"reason":  "subscription authority changed",
					})
				}
				if !ok {
					// Another concurrent waiter already claimed this delivery; keep waiting.
					continue
				}
				env = claimed
			}
			out, _ := formatEnvelopeOutput(env)
			status := 0
			if env.Reason == queryengine.DeliveryTerminal && env.TerminalReason != queryengine.TerminalCompleted {
				status = 1
			}
			return WatchWaitResult{Status: status, Envelope: &env, Output: out}, nil, nil
		case <-capDone:
			if cancelWatchID != "" {
				_ = p.Engine.Cancel(ctx, cancelWatchID)
			}
			return WatchWaitResult{Status: 124, Capped: true}, nil, nil
		case <-ctx.Done():
			if cancelWatchID != "" {
				_ = p.Engine.Cancel(context.Background(), cancelWatchID)
			}
			return WatchWaitResult{}, nil, ctx.Err()
		}
	}
}

func (p *EngineWatchPort) Subscribe(ctx context.Context, parsed queryengine.ParsedBuiltin) (WatchSubscribeResult, *sqlshape.Refusal, error) {
	if p.Engine == nil {
		return WatchSubscribeResult{}, nil, errors.New("watch engine unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return WatchSubscribeResult{}, nil, err
	}
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return WatchSubscribeResult{}, nil, queryengine.ErrAuthorityUnavailable
	}
	id := uuid.NewString()
	watchID := "sub_" + id
	handle := "w_" + id

	var expiresAt time.Time
	if parsed.Expires != "" {
		if d, ok := commandprogram.ParseDuration(parsed.Expires); ok && d > 0 {
			expiresAt = time.Now().UTC().Add(d)
		} else if d, err := time.ParseDuration(parsed.Expires); err == nil && d > 0 {
			expiresAt = time.Now().UTC().Add(d)
		} else if t, err := time.Parse(time.RFC3339, parsed.Expires); err == nil {
			expiresAt = t.UTC()
		} else {
			return WatchSubscribeResult{}, nil, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
				"command": "subscribe",
				"expires": parsed.Expires,
				"reason":  "malformed --expires duration or RFC3339 timestamp",
			})
		}
	}

	res, ref, err := p.Engine.Register(ctx, queryengine.RegisterInput{
		WatchID:      watchID,
		Handle:       handle,
		Class:        queryengine.ClassAgent,
		Route:        route,
		Request:      analyzeReqFromParsed(parsed, p.Destination),
		Repeat:       parsed.Repeat,
		DeliveryMode: parsed.Deliver,
		ExpiresAt:    expiresAt,
		Standing:     parsed.Standing,
	})
	if ref != nil || err != nil {
		return WatchSubscribeResult{}, ref, err
	}
	return WatchSubscribeResult{
		Handle:      res.Handle,
		WaitCommand: "wait " + res.Handle,
		State:       res.State,
	}, nil, nil
}

func (p *EngineWatchPort) SubscribeControl(ctx context.Context, parsed queryengine.ParsedBuiltin) (WatchControlResult, error) {
	if p.Engine == nil {
		return WatchControlResult{}, errors.New("watch engine unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return WatchControlResult{}, err
	}
	switch parsed.ControlOp {
	case "stop":
		if err := p.Engine.CancelForRoute(ctx, route, parsed.Handle); err != nil {
			return WatchControlResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
				"command": "subscribe",
				"handle":  parsed.Handle,
				"reason":  "subscription handle not found or not owned by session",
			})
		}
		return WatchControlResult{Handle: parsed.Handle, Op: "stop", State: string(queryengine.StateTerminal)}, nil
	case "pause":
		if err := p.Engine.PauseForRoute(ctx, route, parsed.Handle); err != nil {
			return WatchControlResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
				"command": "subscribe",
				"handle":  parsed.Handle,
				"reason":  "cannot pause subscription handle",
			})
		}
		return WatchControlResult{Handle: parsed.Handle, Op: "pause", State: string(queryengine.StatePaused)}, nil
	case "resume":
		if err := p.Engine.ResumeForRoute(ctx, route, parsed.Handle); err != nil {
			return WatchControlResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
				"command": "subscribe",
				"handle":  parsed.Handle,
				"reason":  "cannot resume subscription handle",
			})
		}
		return WatchControlResult{Handle: parsed.Handle, Op: "resume", State: string(queryengine.StateArmed)}, nil
	case "deliver":
		if err := p.Engine.SetDeliveryModeForRoute(ctx, route, parsed.Handle, parsed.Deliver); err != nil {
			return WatchControlResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
				"command": "subscribe",
				"handle":  parsed.Handle,
				"reason":  "cannot update delivery mode for subscription handle",
			})
		}
		return WatchControlResult{Handle: parsed.Handle, Op: "deliver", State: parsed.Deliver}, nil
	default:
		return WatchControlResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
			"command": "subscribe",
			"op":      parsed.ControlOp,
			"reason":  "unsupported subscribe control operation",
		})
	}
}

func analyzeReqFromParsed(parsed queryengine.ParsedBuiltin, dest string) sqlshape.AnalyzeRequest {
	return sqlshape.AnalyzeRequest{
		SQL:         parsed.SQL,
		Database:    parsed.Database,
		Mode:        parsed.Mode,
		Params:      parsed.Params,
		Attached:    parsed.Attached,
		On:          parsed.On,
		Keys:        parsed.Keys,
		Since:       parsed.Since,
		Standing:    parsed.Standing,
		Destination: dest,
	}
}

func formatEnvelopeOutput(env queryengine.DeliveryEnvelope) (string, error) {
	b, err := literaljson.Marshal(env)
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

func watchRefusalRejection(cmd string, ref *sqlshape.Refusal) error {
	data := map[string]any{
		"command": cmd,
		"reason":  string(ref.Reason),
	}
	if ref.Relation != "" {
		data["relation"] = ref.Relation
	}
	if ref.Column != "" {
		data["column"] = ref.Column
	}
	if ref.Function != "" {
		data["function"] = ref.Function
	}
	if ref.Kind != "" {
		data["kind"] = ref.Kind
	}
	if ref.CatalogReason != "" {
		data["catalog_reason"] = ref.CatalogReason
	}
	return toolrejection.RejectInvalidArguments(policycode.WatchQueryUnwatchable, data)
}

func waitBuiltin(jobs *SessionJobs, port WatchBuiltinPort, maxSleep func(context.Context) time.Duration) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		args := request.Argv.Values()[1:]
		hasRecords := port != nil && port.HasRecordsDB(ctx)
		parsed, ref, parseErr := queryengine.ParseWaitArgs(args, hasRecords)
		if ref != nil {
			return refusedResult(policycode.WatchQueryUnwatchable), watchRefusalRejection("wait", ref)
		}
		if parseErr != nil {
			// Fall back to bash job wait ONLY for non-flag operands (e.g. a custom
			// session job handle), never for unsupported -... or --... flags.
			if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
				return runBashJobWait(ctx, jobs, request, args, false)
			}
			return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": parseErr.Error()})
		}

		var capDuration time.Duration
		if maxSleep != nil {
			capDuration = maxSleep(ctx)
		}

		switch parsed.Kind {
		case queryengine.BuiltinBashJobWait:
			if parsed.WaitVar != "" {
				return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
					"command": "wait",
					"option":  "-p",
					"reason":  "wait -p variable assignment is not supported in host command programs",
				})
			}
			return runBashJobWait(ctx, jobs, request, parsed.JobIDs, parsed.WaitNext)

		case queryengine.BuiltinHandleWait:
			if port == nil {
				return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": "watch runtime unavailable"})
			}
			res, err := port.WaitHandle(ctx, parsed.Handle, request.Wait, capDuration)
			if err != nil {
				if reject := toolrejection.AsToolReject(err); reject != nil {
					return refusedResult(reject.Code), err
				}
				return ownerFailure(err), err
			}
			if res.Capped {
				_, _ = fmt.Fprintf(nonNilWriter(streams.Error), "wait: reached coordinator_max_sleep_ms cap\n")
				return readResult(124), nil
			}
			if res.Envelope != nil && res.Envelope.Untrusted {
				MarkUntrustedOutput(ctx)
			}
			if res.Output != "" {
				if _, err := fmt.Fprint(nonNilWriter(streams.Output), res.Output); err != nil {
					return readFailure(err), err
				}
			}
			return readResult(res.Status), nil

		case queryengine.BuiltinQueryWait:
			if port == nil {
				return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": "watch runtime unavailable"})
			}
			if parsed.Preview {
				prev, err := port.Preview(ctx, parsed)
				if err != nil {
					return ownerFailure(err), err
				}
				if !prev.Admitted && prev.Refusal != nil {
					return refusedResult(policycode.WatchQueryUnwatchable), watchRefusalRejection("wait", prev.Refusal)
				}
				b, err := literaljson.Marshal(prev)
				if err != nil {
					return ownerFailure(err), err
				}
				if _, err := fmt.Fprintf(nonNilWriter(streams.Output), "%s\n", string(b)); err != nil {
					return readFailure(err), err
				}
				return readResult(0), nil
			}
			res, wRef, err := port.WaitQuery(ctx, parsed, request.Wait, capDuration)
			if wRef != nil {
				return refusedResult(policycode.WatchQueryUnwatchable), watchRefusalRejection("wait", wRef)
			}
			if err != nil {
				if reject := toolrejection.AsToolReject(err); reject != nil {
					return refusedResult(reject.Code), err
				}
				return ownerFailure(err), err
			}
			if res.Capped {
				_, _ = fmt.Fprintf(nonNilWriter(streams.Error), "wait: reached coordinator_max_sleep_ms cap\n")
				return readResult(124), nil
			}
			if res.Envelope != nil && res.Envelope.Untrusted {
				MarkUntrustedOutput(ctx)
			}
			if res.Output != "" {
				if _, err := fmt.Fprint(nonNilWriter(streams.Output), res.Output); err != nil {
					return readFailure(err), err
				}
			}
			return readResult(res.Status), nil
		}

		return runBashJobWait(ctx, jobs, request, args, false)
	})
}

func runBashJobWait(ctx context.Context, jobs *SessionJobs, request commandprogram.OperationRequest, handles []string, waitNext bool) (toolcontract.ProducerResult, error) {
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
	if waitNext {
		if len(exact) == 0 {
			return readResult(127), nil
		}
		if len(exact) == 1 {
			result, err := jobs.Wait(ctx, exact[0], request.Wait, strings.Join(request.Argv.Values(), " "))
			if err != nil {
				if reject := toolrejection.AsToolReject(err); reject != nil && reject.Data != nil {
					reject.Data["command"] = "wait"
				}
				return ownerFailure(err), err
			}
			return toolcontract.ProducerResult{Status: result.Status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: result.Status == 0, EffectCertainty: toolcontract.EffectNone}, nil
		}
		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		type waitOutcome struct {
			res toolcontract.ProducerResult
			err error
		}
		ch := make(chan waitOutcome, len(exact))
		stmt := strings.Join(request.Argv.Values(), " ")
		for _, handle := range exact {
			h := handle
			go func() {
				res, err := jobs.Wait(waitCtx, h, request.Wait, stmt)
				ch <- waitOutcome{res: res, err: err}
			}()
		}
		first := <-ch
		cancel()
		if first.err != nil {
			if reject := toolrejection.AsToolReject(first.err); reject != nil && reject.Data != nil {
				reject.Data["command"] = "wait"
			}
			return ownerFailure(first.err), first.err
		}
		return toolcontract.ProducerResult{Status: first.res.Status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: first.res.Status == 0, EffectCertainty: toolcontract.EffectNone}, nil
	}
	last := readResult(0)
	for _, handle := range exact {
		result, err := jobs.Wait(ctx, handle, request.Wait, strings.Join(request.Argv.Values(), " "))
		if err != nil {
			if reject := toolrejection.AsToolReject(err); reject != nil && reject.Data != nil {
				reject.Data["command"] = "wait"
			}
			return ownerFailure(err), err
		}
		if named {
			last = toolcontract.ProducerResult{Status: result.Status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: result.Status == 0, EffectCertainty: toolcontract.EffectNone}
		}
	}
	return last, nil
}

func subscribeBuiltin(port WatchBuiltinPort) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		if port == nil {
			return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "subscribe", "reason": "watch runtime unavailable"})
		}
		args := request.Argv.Values()[1:]
		parsed, ref, parseErr := queryengine.ParseSubscribeArgs(args)
		if ref != nil {
			return refusedResult(policycode.WatchQueryUnwatchable), watchRefusalRejection("subscribe", ref)
		}
		if parseErr != nil {
			return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "subscribe", "reason": parseErr.Error()})
		}
		if parsed.Kind == queryengine.BuiltinSubscribeCtl {
			res, err := port.SubscribeControl(ctx, parsed)
			if err != nil {
				if reject := toolrejection.AsToolReject(err); reject != nil {
					return refusedResult(reject.Code), err
				}
				return ownerFailure(err), err
			}
			if _, err := fmt.Fprintf(nonNilWriter(streams.Output), "%s %s\n", res.Handle, res.State); err != nil {
				return readFailure(err), err
			}
			return readResult(0), nil
		}
		if parsed.Preview {
			prev, err := port.Preview(ctx, parsed)
			if err != nil {
				return ownerFailure(err), err
			}
			if !prev.Admitted && prev.Refusal != nil {
				return refusedResult(policycode.WatchQueryUnwatchable), watchRefusalRejection("subscribe", prev.Refusal)
			}
			b, err := literaljson.Marshal(prev)
			if err != nil {
				return ownerFailure(err), err
			}
			if _, err := fmt.Fprintf(nonNilWriter(streams.Output), "%s\n", string(b)); err != nil {
				return readFailure(err), err
			}
			return readResult(0), nil
		}
		res, sRef, err := port.Subscribe(ctx, parsed)
		if sRef != nil {
			return refusedResult(policycode.WatchQueryUnwatchable), watchRefusalRejection("subscribe", sRef)
		}
		if err != nil {
			return ownerFailure(err), err
		}
		if _, err := fmt.Fprintf(nonNilWriter(streams.Output), "%s\n%s\n", res.Handle, res.WaitCommand); err != nil {
			return readFailure(err), err
		}
		return readResult(0), nil
	})
}
