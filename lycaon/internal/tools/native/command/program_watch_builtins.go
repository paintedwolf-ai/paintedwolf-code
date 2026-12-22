package command

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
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

// EngineWatchPort bridges WatchBuiltinPort directly onto a live *queryengine.Engine
// for one session route.
type EngineWatchPort struct {
	Engine       *queryengine.Engine
	Route        queryengine.RouteContext
	RecordsDB    bool
	Destination  string
	seq          atomic.Int64
	mu           sync.Mutex
	waiters      map[string]chan queryengine.DeliveryEnvelope
	handleLedger map[string][]queryengine.DeliveryEnvelope
}

var _ WatchBuiltinPort = (*EngineWatchPort)(nil)

// NotifyDelivery delivers an engine envelope to any active `wait <db>` or
// `wait <handle>` waiter owned by this port. Wire this into Engine's OnDelivery
// or PresentationArbiter callback.
func (p *EngineWatchPort) NotifyDelivery(env queryengine.DeliveryEnvelope) {
	p.mu.Lock()
	ch, ok := p.waiters[env.WatchID]
	if ok {
		delete(p.waiters, env.WatchID)
	}
	hch, hok := p.waiters[env.Handle]
	if hok {
		delete(p.waiters, env.Handle)
	} else if env.Handle != "" {
		if p.handleLedger == nil {
			p.handleLedger = map[string][]queryengine.DeliveryEnvelope{}
		}
		p.handleLedger[env.Handle] = append(p.handleLedger[env.Handle], env)
	}
	p.mu.Unlock()

	if ok {
		select {
		case ch <- env:
		default:
		}
	}
	if hok {
		select {
		case hch <- env:
		default:
		}
	}
}

func (p *EngineWatchPort) HasRecordsDB(_ context.Context) bool { return p.RecordsDB }

func (p *EngineWatchPort) Preview(ctx context.Context, parsed queryengine.ParsedBuiltin) (queryengine.PreviewResult, error) {
	if p.Engine == nil {
		return queryengine.PreviewResult{}, errors.New("watch engine unavailable")
	}
	req := analyzeReqFromParsed(parsed, p.Destination)
	return p.Engine.Preview(ctx, p.Route, req)
}

func (p *EngineWatchPort) WaitQuery(ctx context.Context, parsed queryengine.ParsedBuiltin, execWait *commandprogram.ExecutionWait, capDuration time.Duration) (WatchWaitResult, *sqlshape.Refusal, error) {
	if p.Engine == nil {
		return WatchWaitResult{}, nil, errors.New("watch engine unavailable")
	}
	id := p.seq.Add(1)
	watchID := fmt.Sprintf("wait_%s_%d", p.Route.SessionID, id)
	handle := fmt.Sprintf("watch#wait_%d", id)

	ch := make(chan queryengine.DeliveryEnvelope, 1)
	p.mu.Lock()
	if p.waiters == nil {
		p.waiters = map[string]chan queryengine.DeliveryEnvelope{}
	}
	p.waiters[watchID] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiters, watchID)
		p.mu.Unlock()
	}()

	res, ref, err := p.Engine.Register(ctx, queryengine.RegisterInput{
		WatchID: watchID,
		Handle:  handle,
		Class:   queryengine.ClassAgent,
		Route:   p.Route,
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

	return p.awaitDelivery(ctx, ch, watchID, execWait, capDuration, fmt.Sprintf("wait %q %q", parsed.Database, parsed.SQL))
}

func (p *EngineWatchPort) WaitHandle(ctx context.Context, handle string, execWait *commandprogram.ExecutionWait, capDuration time.Duration) (WatchWaitResult, error) {
	if p.Engine == nil {
		return WatchWaitResult{}, errors.New("watch engine unavailable")
	}
	p.mu.Lock()
	if queued := p.handleLedger[handle]; len(queued) > 0 {
		env := queued[0]
		p.handleLedger[handle] = queued[1:]
		p.mu.Unlock()
		out, _ := formatEnvelopeOutput(env)
		return WatchWaitResult{Status: 0, Envelope: &env, Output: out}, nil
	}
	ch := make(chan queryengine.DeliveryEnvelope, 1)
	if p.waiters == nil {
		p.waiters = map[string]chan queryengine.DeliveryEnvelope{}
	}
	p.waiters[handle] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiters, handle)
		p.mu.Unlock()
	}()

	res, _, err := p.awaitDelivery(ctx, ch, "", execWait, capDuration, "wait "+handle)
	return res, err
}

func (p *EngineWatchPort) awaitDelivery(
	ctx context.Context,
	ch <-chan queryengine.DeliveryEnvelope,
	cancelWatchID string,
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

	select {
	case env := <-ch:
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

func (p *EngineWatchPort) Subscribe(ctx context.Context, parsed queryengine.ParsedBuiltin) (WatchSubscribeResult, *sqlshape.Refusal, error) {
	if p.Engine == nil {
		return WatchSubscribeResult{}, nil, errors.New("watch engine unavailable")
	}
	id := p.seq.Add(1)
	watchID := fmt.Sprintf("sub_%s_%d", p.Route.SessionID, id)
	handle := fmt.Sprintf("watch#%d", id)

	var expiresAt time.Time
	if parsed.Expires != "" {
		if d, ok := commandprogram.ParseDuration(parsed.Expires); ok {
			expiresAt = time.Now().UTC().Add(d)
		} else if t, err := time.Parse(time.RFC3339, parsed.Expires); err == nil {
			expiresAt = t.UTC()
		}
	}

	res, ref, err := p.Engine.Register(ctx, queryengine.RegisterInput{
		WatchID:   watchID,
		Handle:    handle,
		Class:     queryengine.ClassAgent,
		Route:     p.Route,
		Request:   analyzeReqFromParsed(parsed, p.Destination),
		Repeat:    parsed.Repeat,
		ExpiresAt: expiresAt,
		Standing:  parsed.Standing,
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
	switch parsed.ControlOp {
	case "stop":
		// Look up subscription by handle first, then by watch ID.
		if sub, ok := p.Engine.SubscriptionByHandle(parsed.Handle); ok {
			if err := p.Engine.Cancel(ctx, sub.WatchID); err != nil {
				return WatchControlResult{}, err
			}
			return WatchControlResult{Handle: parsed.Handle, Op: "stop", State: string(queryengine.StateTerminal)}, nil
		}
		if sub, ok := p.Engine.Subscription(parsed.Handle); ok {
			if err := p.Engine.Cancel(ctx, sub.WatchID); err != nil {
				return WatchControlResult{}, err
			}
			return WatchControlResult{Handle: parsed.Handle, Op: "stop", State: string(queryengine.StateTerminal)}, nil
		}
		return WatchControlResult{}, toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{"command": "subscribe", "handle": parsed.Handle, "reason": "unknown subscription handle"})
	default:
		return WatchControlResult{Handle: parsed.Handle, Op: parsed.ControlOp, State: "updated"}, nil
	}
}

func analyzeReqFromParsed(parsed queryengine.ParsedBuiltin, dest string) sqlshape.AnalyzeRequest {
	return sqlshape.AnalyzeRequest{
		SQL:         parsed.SQL,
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
	b, err := json.Marshal(env)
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
	return toolrejection.RejectInvalidArguments(ref.Code, data)
}

func waitBuiltin(jobs *SessionJobs, port WatchBuiltinPort, maxSleep func(context.Context) time.Duration) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		args := request.Argv.Values()[1:]
		hasRecords := port != nil && port.HasRecordsDB(ctx)
		parsed, ref, parseErr := queryengine.ParseWaitArgs(args, hasRecords)
		if ref != nil {
			return refusedResult(ref.Code), watchRefusalRejection("wait", ref)
		}
		if parseErr != nil {
			// Fall back to bash job wait when a non-numeric job reference (like %1
			// or a custom handle) was passed and no query flags were used.
			if len(args) > 0 && !strings.HasPrefix(args[0], "--") {
				return runBashJobWait(ctx, jobs, request, args)
			}
			return refusedResult("COMMAND_OPERAND_INVALID"), toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{"command": "wait", "reason": parseErr.Error()})
		}

		var capDuration time.Duration
		if maxSleep != nil {
			capDuration = maxSleep(ctx)
		}

		switch parsed.Kind {
		case queryengine.BuiltinBashJobWait:
			return runBashJobWait(ctx, jobs, request, parsed.JobIDs)

		case queryengine.BuiltinHandleWait:
			if port == nil {
				return refusedResult("COMMAND_OPERAND_INVALID"), toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{"command": "wait", "reason": "watch runtime unavailable"})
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
			if res.Output != "" {
				if _, err := fmt.Fprint(nonNilWriter(streams.Output), res.Output); err != nil {
					return readFailure(err), err
				}
			}
			return readResult(res.Status), nil

		case queryengine.BuiltinQueryWait:
			if port == nil {
				return refusedResult("COMMAND_OPERAND_INVALID"), toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{"command": "wait", "reason": "watch runtime unavailable"})
			}
			if parsed.Preview {
				prev, err := port.Preview(ctx, parsed)
				if err != nil {
					return ownerFailure(err), err
				}
				if !prev.Admitted && prev.Refusal != nil {
					return refusedResult(prev.Refusal.Code), watchRefusalRejection("wait", prev.Refusal)
				}
				b, err := json.Marshal(prev)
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
				return refusedResult(wRef.Code), watchRefusalRejection("wait", wRef)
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
			if res.Output != "" {
				if _, err := fmt.Fprint(nonNilWriter(streams.Output), res.Output); err != nil {
					return readFailure(err), err
				}
			}
			return readResult(res.Status), nil
		}

		return runBashJobWait(ctx, jobs, request, args)
	})
}

func runBashJobWait(ctx context.Context, jobs *SessionJobs, request commandprogram.OperationRequest, handles []string) (toolcontract.ProducerResult, error) {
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
	last := readResult(0)
	for _, handle := range exact {
		result, err := jobs.Wait(ctx, handle, request.Wait, strings.Join(request.Argv.Values(), " "))
		if err != nil {
			if reject := toolrejection.AsToolReject(err); reject != nil && reject.Data != nil {
				reject.Data["command"] = "wait"
			}
			return ownerFailure(err), err
		}
		// Only a named job's status is reported; a bare wait is status 0
		// unless a job's refusal or host failure returned above.
		if named {
			last = toolcontract.ProducerResult{Status: result.Status, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: result.Status == 0, EffectCertainty: toolcontract.NoEffect}
		}
	}
	return last, nil
}

func subscribeBuiltin(port WatchBuiltinPort) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		if port == nil {
			return refusedResult("COMMAND_OPERAND_INVALID"), toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{"command": "subscribe", "reason": "watch runtime unavailable"})
		}
		args := request.Argv.Values()[1:]
		parsed, ref, parseErr := queryengine.ParseSubscribeArgs(args)
		if ref != nil {
			return refusedResult(ref.Code), watchRefusalRejection("subscribe", ref)
		}
		if parseErr != nil {
			return refusedResult("COMMAND_OPERAND_INVALID"), toolrejection.RejectInvalidArguments("COMMAND_OPERAND_INVALID", map[string]any{"command": "subscribe", "reason": parseErr.Error()})
		}
		if parsed.Kind == queryengine.BuiltinSubscribeCtl {
			res, err := port.SubscribeControl(ctx, parsed)
			if err != nil {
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
				return refusedResult(prev.Refusal.Code), watchRefusalRejection("subscribe", prev.Refusal)
			}
			b, err := json.Marshal(prev)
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
			return refusedResult(sRef.Code), watchRefusalRejection("subscribe", sRef)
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
