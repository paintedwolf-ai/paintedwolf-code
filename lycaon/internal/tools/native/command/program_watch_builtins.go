package command

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// WatchWaitResult is the outcome of a blocking `wait <db> "<SELECT>"` or `wait <handle>`.
type WatchWaitResult struct {
	Status   int
	Capped   bool
	Envelope *queryengine.DeliveryEnvelope
	Output   string

	fire  tools.ShownFire
	shown func(tools.ShownFire)
}

// print writes the wait's fire. A printed fire goes with the program's result;
// one that could not be printed waits for the next wait.
func (r WatchWaitResult) print(output io.Writer) error {
	if r.Output == "" {
		return nil
	}
	if _, err := fmt.Fprint(output, r.Output); err != nil {
		tools.ReleaseFires([]tools.ShownFire{r.fire})
		return err
	}
	if r.shown != nil && r.fire.ID != "" {
		r.shown(r.fire)
	}
	return nil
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
	Subscribe(ctx context.Context, invocationID string, parsed queryengine.ParsedBuiltin) (WatchSubscribeResult, *sqlshape.Refusal, error)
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
	// Shown receives each fire a wait printed.
	Shown func(tools.ShownFire)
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

func (p *EngineWatchPort) register(ctx context.Context, in queryengine.RegisterInput) (queryengine.RegisterResult, *sqlshape.Refusal, error) {
	res, refusal, err := p.Engine.Register(ctx, in)
	if errors.Is(err, queryengine.ErrTooManySubscriptions) {
		err = toolrejection.RejectInvalidArguments(policycode.WatchSubscriptionsFull, map[string]any{
			"watch_reclaimable_handles": p.Engine.LiveHandles(in.Route.SessionID),
		})
	}
	return res, refusal, err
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

	// Listen first, so a fire between registration and the wait is not missed.
	offers, unreg := p.Arbiter.RegisterWaiter(handle)
	defer unreg()

	_, ref, err := p.register(ctx, queryengine.RegisterInput{
		WatchID:      watchID,
		Handle:       handle,
		Route:        route,
		Request:      analyzeReqFromParsed(parsed, p.Destination),
		Repeat:       false,
		DeliveryMode: queryengine.DeliverToWait,
	})
	if ref != nil || err != nil {
		return WatchWaitResult{}, ref, err
	}
	res, err := awaitFire(ctx, offers, func() (WatchWaitResult, bool, error) {
		return p.reserve(ctx, handle)
	}, execWait, capDuration, fmt.Sprintf("wait %q %q", parsed.Database, parsed.SQL))
	// Nobody else can receive from this watch. It has ended already when its
	// condition was met, and a notice such as a changed basis leaves it live.
	_ = p.Engine.Cancel(context.WithoutCancel(ctx), watchID)
	return res, nil, err
}

func (p *EngineWatchPort) WaitHandle(ctx context.Context, handle string, execWait *commandprogram.ExecutionWait, capDuration time.Duration) (WatchWaitResult, error) {
	if p.Engine == nil || p.Arbiter == nil {
		return WatchWaitResult{}, errors.New("watch engine or delivery arbiter unavailable")
	}
	offers, unreg := p.Arbiter.RegisterWaiter(handle)
	defer unreg()
	return awaitFire(ctx, offers, func() (WatchWaitResult, bool, error) {
		// Fail closed: the handle must exist, belong to the caller and still be
		// authorized each time a fire is taken.
		route, err := p.currentRoute(ctx)
		if errors.Is(err, queryengine.ErrAuthorityRevoked) {
			return p.unreadable(ctx, handle, err)
		}
		if err != nil {
			return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, err)
		}
		// Asked first, because an ended subscription is not kept after a restart.
		if err := p.drained(ctx, handle, route); err != nil {
			return WatchWaitResult{}, false, err
		}
		_, err = p.Engine.AuthorizeHandle(ctx, route, handle)
		if errors.Is(err, queryengine.ErrAuthorityRevoked) {
			return p.unreadable(ctx, handle, err)
		}
		if err != nil {
			return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, err)
		}
		return p.reserve(ctx, handle)
	}, execWait, capDuration, "wait "+handle)
}

// unreadable tells the end of a subscription whose query its session may no
// longer read. The notice holds no data, so it needs no permission.
func (p *EngineWatchPort) unreadable(ctx context.Context, handle string, cause error) (WatchWaitResult, bool, error) {
	ended, err := p.Engine.EndUnreadable(ctx, p.Route, handle)
	if err != nil {
		return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	if !ended {
		return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, cause)
	}
	fire, ok, err := p.Arbiter.Reserve(ctx, handle, p.Route)
	if err != nil {
		return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	return p.taken(ctx, handle, p.Route, fire, ok)
}

// waitHandleFailure refuses a handle that names none of the session's
// subscriptions, or one it reads under another view. Any other failure
// says nothing about the handle, whose subscription goes on.
func waitHandleFailure(ctx context.Context, handle string, err error) error {
	switch {
	case errors.Is(err, queryengine.ErrAuthorityUnavailable):
		return waitHandleRejection(handle, "no subscription of this session has this handle")
	case errors.Is(err, queryengine.ErrAuthorityRevoked):
		slog.WarnContext(ctx, "watch query is no longer readable", "handle", handle, "error", err)
		return waitHandleRejection(handle, "this session may no longer read what the subscription watches")
	case ctx.Err() != nil || toolrejection.AsToolReject(err) != nil:
		return err
	}
	slog.WarnContext(ctx, "watch result could not be read", "handle", handle, "error", err)
	return toolrejection.RejectInvalidArguments(policycode.WatchResultUnreadable, map[string]any{"command": "wait", "handle": handle})
}

// waitHandleResult settles a wait that printed nothing. It took no result.
func waitHandleResult(err error) (toolcontract.ProducerResult, error) {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return refusedResult(reject.Code), err
	}
	return readFailure(err), err
}

func waitHandleRejection(handle, reason string) error {
	return toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
		"command": "wait", "handle": handle, "reason": reason,
	})
}

// drained refuses a wait on a subscription that ended and has told everything.
func (p *EngineWatchPort) drained(ctx context.Context, handle string, route queryengine.RouteContext) error {
	drained, err := p.Arbiter.Drained(ctx, handle, route)
	if err != nil {
		return waitHandleFailure(ctx, handle, err)
	}
	if !drained {
		return nil
	}
	return toolrejection.RejectInvalidArguments(policycode.WaitHandleDrained, map[string]any{"command": "wait", "handle": handle})
}

// reserve holds the next fire of handle for this wait. A refusal leaves it
// waiting.
func (p *EngineWatchPort) reserve(ctx context.Context, handle string) (WatchWaitResult, bool, error) {
	route, err := p.currentRoute(ctx)
	if err != nil {
		return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	fire, ok, err := p.Arbiter.Reserve(ctx, handle, route)
	if errors.Is(err, queryengine.ErrVisibilityChanged) {
		if err := p.Engine.ReconsiderFires(ctx, route, handle); err != nil {
			return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, err)
		}
		fire, ok, err = p.Arbiter.Reserve(ctx, handle, route)
		if errors.Is(err, queryengine.ErrVisibilityChanged) {
			// The evaluation that replaces them offers its own.
			return WatchWaitResult{}, false, nil
		}
	}
	if err != nil {
		return WatchWaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	return p.taken(ctx, handle, route, fire, ok)
}

// taken returns a held fire as the result of a wait. Without one, the wait goes
// on or learns that nothing is left.
func (p *EngineWatchPort) taken(ctx context.Context, handle string, route queryengine.RouteContext, fire queryengine.Fire, ok bool) (WatchWaitResult, bool, error) {
	if !ok {
		return WatchWaitResult{}, false, p.drained(ctx, handle, route)
	}
	output, err := formatEnvelopeOutput(fire.Envelope)
	if err != nil {
		fire.Release()
		return WatchWaitResult{}, false, err
	}
	res := WatchWaitResult{Envelope: &fire.Envelope, Output: output, fire: tools.ShownFire{ID: fire.ID, Release: fire.Release}, shown: p.Shown}
	if fire.Envelope.Reason == queryengine.DeliveryTerminal && fire.Envelope.TerminalReason != queryengine.TerminalCompleted {
		res.Status = 1
	}
	return res, true, nil
}

// awaitFire returns what take reserves, now or after a later offer.
func awaitFire(
	ctx context.Context,
	offers <-chan struct{},
	take func() (WatchWaitResult, bool, error),
	execWait *commandprogram.ExecutionWait,
	capDuration time.Duration,
	statement string,
) (WatchWaitResult, error) {
	if res, ok, err := take(); ok || err != nil {
		return res, err
	}
	limited, release := ctx, func() bool { return false }
	if capDuration > 0 {
		limited, release = execWait.Expire(ctx, execWait.Now().Add(capDuration), statement)
	}
	defer release()
	unblock, err := execWait.Block(ctx, commandprogram.WaitState{Statement: statement})
	if err != nil {
		return WatchWaitResult{}, err
	}
	defer unblock()
	for {
		select {
		case <-offers:
			// Another wait on this handle may have taken the offered fire.
			if res, ok, err := take(); ok || err != nil {
				return res, err
			}
		case <-limited.Done():
			if ctx.Err() == nil && release() {
				return WatchWaitResult{Status: 124, Capped: true}, nil
			}
			return WatchWaitResult{}, ctx.Err()
		}
	}
}

func (p *EngineWatchPort) Subscribe(ctx context.Context, invocationID string, parsed queryengine.ParsedBuiltin) (WatchSubscribeResult, *sqlshape.Refusal, error) {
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
			expiresAt = p.Engine.Now().Add(d)
		} else if d, err := time.ParseDuration(parsed.Expires); err == nil && d > 0 {
			expiresAt = p.Engine.Now().Add(d)
		} else if t, err := time.Parse(time.RFC3339, parsed.Expires); err == nil && t.After(p.Engine.Now()) {
			expiresAt = t.UTC()
		} else {
			return WatchSubscribeResult{}, nil, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
				"command": "subscribe",
				"expires": parsed.Expires,
				"reason":  "--expires wants a duration or an RFC3339 timestamp in the future",
			})
		}
	}

	res, ref, err := p.register(ctx, queryengine.RegisterInput{
		WatchID:      watchID,
		Handle:       handle,
		InvocationID: invocationID,
		Route:        route,
		Request:      analyzeReqFromParsed(parsed, p.Destination),
		Repeat:       parsed.Repeat,
		DeliveryMode: parsed.Deliver,
		ExpiresAt:    expiresAt,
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
		return WatchControlResult{Handle: parsed.Handle, Op: "pause", State: "paused"}, nil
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
		return WatchControlResult{Handle: parsed.Handle, Op: "deliver", State: string(parsed.Deliver)}, nil
	default:
		return WatchControlResult{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{
			"command": "subscribe",
			"op":      parsed.ControlOp,
			"reason":  "unsupported subscribe control operation",
		})
	}
}

// databaseAddress turns the operand of a named database, as a program writes
// it, into the address that a watch keeps.
type databaseAddress func(operand string) (string, *toolrejection.ToolReject)

// programDatabases accepts the operands that sqlite3 accepts in this program.
func programDatabases(paths *projectpaths.ProgramPaths) databaseAddress {
	return func(operand string) (string, *toolrejection.ToolReject) {
		if paths.ToolContext().Host.Databases == nil {
			return operand, nil
		}
		_, entry, err := projectpaths.DatabaseOperand(paths, operand)
		if err != nil {
			return "", projectpaths.DatabaseRejection(paths, operand, projectpaths.DatabaseRawRead)
		}
		return queryengine.DatabaseAddressPrefix + entry.Name, nil
	}
}

// name replaces the database operands of a query by their addresses.
func (d databaseAddress) name(parsed *queryengine.ParsedBuiltin) *toolrejection.ToolReject {
	if parsed.Database == "" {
		parsed.Database = queryengine.RecordsDatabase
	} else {
		address, reject := d(parsed.Database)
		if reject != nil {
			return reject
		}
		parsed.Database = address
	}
	for alias, operand := range parsed.Attached {
		address, reject := d(operand)
		if reject != nil {
			return reject
		}
		parsed.Attached[alias] = address
	}
	return nil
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
		Destination: dest,
	}
}

// refusedQuery refuses cmd. A query whose first answer could not be read is not
// one that cannot be watched, so it has a code of its own.
func refusedQuery(cmd string, ref *sqlshape.Refusal) (toolcontract.ProducerResult, error) {
	code := policycode.WatchQueryUnwatchable
	if slices.Contains([]sqlshape.RefusalReason{sqlshape.RefusalBudget, sqlshape.RefusalUnsettledInputs, sqlshape.RefusalRecordsUnavailable}, ref.Reason) {
		code = policycode.WatchQueryEvaluationFailed
	}
	return refusedResult(code), watchRefusalRejection(code, cmd, ref)
}

// queryFailure refuses a query that the host failed to answer. Nothing is
// watched then, and a program that failed without a word would not say so.
func queryFailure(ctx context.Context, cmd string, err error) (toolcontract.ProducerResult, error) {
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return refusedResult(reject.Code), err
	}
	if ctx.Err() != nil {
		return ownerFailure(err), err
	}
	slog.WarnContext(ctx, "watch query failed", "command", cmd, "error", err)
	return refusedQuery(cmd, &sqlshape.Refusal{Reason: sqlshape.RefusalRecordsUnavailable})
}

func watchRefusalRejection(code policycode.Code, cmd string, ref *sqlshape.Refusal) error {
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
	if ref.Limit != "" {
		data["limit"] = ref.Limit
	}
	if ref.SQLError != "" {
		data["sql_error"] = ref.SQLError
	}
	return toolrejection.RejectInvalidArguments(code, data)
}

func waitCapped(streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
	_, _ = fmt.Fprintln(nonNilWriter(streams.Error), "wait: reached coordinator_max_sleep_ms cap")
	return readResult(124), nil
}

func waitBuiltin(jobs *SessionJobs, port WatchBuiltinPort, databases databaseAddress, maxSleep func(context.Context) time.Duration) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		var capDuration time.Duration
		if maxSleep != nil {
			capDuration = maxSleep(ctx)
		}
		waitForJobs := func(ctx context.Context, handles []string, next bool) (toolcontract.ProducerResult, error) {
			if capDuration <= 0 {
				return runBashJobWait(ctx, jobs, request, handles, next)
			}
			limited, release := request.Wait.Expire(ctx, request.Wait.Now().Add(capDuration), strings.Join(request.Argv.Values(), " "))
			result, err := runBashJobWait(limited, jobs, request, handles, next)
			if expired := release(); expired && err != nil && ctx.Err() == nil {
				return waitCapped(streams)
			}
			return result, err
		}
		args := request.Argv.Values()[1:]
		hasRecords := port != nil && port.HasRecordsDB(ctx)
		parsed, ref, parseErr := queryengine.ParseWaitArgs(args, hasRecords)
		if ref != nil {
			return refusedQuery("wait", ref)
		}
		if parseErr != nil {
			// Fall back to bash job wait ONLY for non-flag operands (e.g. a custom
			// session job handle), never for unsupported -... or --... flags.
			if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
				return waitForJobs(ctx, args, false)
			}
			return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": parseErr.Error()})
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
			return waitForJobs(ctx, parsed.JobIDs, parsed.WaitNext)

		case queryengine.BuiltinHandleWait:
			if port == nil {
				return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": "watch runtime unavailable"})
			}
			res, err := port.WaitHandle(ctx, parsed.Handle, request.Wait, capDuration)
			if err != nil {
				return waitHandleResult(err)
			}
			if res.Capped {
				return waitCapped(streams)
			}
			if res.Envelope != nil && res.Envelope.Untrusted {
				MarkUntrustedOutput(ctx)
			}
			if err := res.print(nonNilWriter(streams.Output)); err != nil {
				return readFailure(err), err
			}
			return readResult(res.Status), nil

		case queryengine.BuiltinQueryWait:
			if port == nil {
				return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "wait", "reason": "watch runtime unavailable"})
			}
			if reject := databases.name(&parsed); reject != nil {
				return refusedResult(reject.Code), reject
			}
			if parsed.Preview {
				prev, err := port.Preview(ctx, parsed)
				if err != nil {
					return queryFailure(ctx, "wait", err)
				}
				if !prev.Admitted && prev.Refusal != nil {
					return refusedQuery("wait", prev.Refusal)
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
				return refusedQuery("wait", wRef)
			}
			if err != nil {
				return queryFailure(ctx, "wait", err)
			}
			if res.Capped {
				return waitCapped(streams)
			}
			if res.Envelope != nil && res.Envelope.Untrusted {
				MarkUntrustedOutput(ctx)
			}
			if err := res.print(nonNilWriter(streams.Output)); err != nil {
				return readFailure(err), err
			}
			return readResult(res.Status), nil
		}

		return waitForJobs(ctx, args, false)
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

func subscribeBuiltin(port WatchBuiltinPort, databases databaseAddress) commandprogram.OperationDispatcher {
	return jobBuiltin(func(ctx context.Context, request commandprogram.OperationRequest, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
		if port == nil {
			return refusedResult(policycode.CommandOperandInvalid), toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"command": "subscribe", "reason": "watch runtime unavailable"})
		}
		args := request.Argv.Values()[1:]
		parsed, ref, parseErr := queryengine.ParseSubscribeArgs(args)
		if ref != nil {
			return refusedQuery("subscribe", ref)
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
		if reject := databases.name(&parsed); reject != nil {
			return refusedResult(reject.Code), reject
		}
		if parsed.Preview {
			prev, err := port.Preview(ctx, parsed)
			if err != nil {
				return queryFailure(ctx, "subscribe", err)
			}
			if !prev.Admitted && prev.Refusal != nil {
				return refusedQuery("subscribe", prev.Refusal)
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
		res, sRef, err := port.Subscribe(ctx, request.Invocation.Identity.ExecutionID, parsed)
		if sRef != nil {
			return refusedQuery("subscribe", sRef)
		}
		if err != nil {
			return queryFailure(ctx, "subscribe", err)
		}
		if _, err := fmt.Fprintf(nonNilWriter(streams.Output), "%s\n%s\n", res.Handle, res.WaitCommand); err != nil {
			return readFailure(err), err
		}
		return readResult(0), nil
	})
}
