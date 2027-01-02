// Package watchcommand is what the command program's `wait` and `subscribe` do
// with a session's watched queries. How a program parks, waits on its jobs and
// settles stays with the program.
package watchcommand

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

// WaitResult is the outcome of a blocking `wait <db> "<SELECT>"` or `wait <handle>`.
type WaitResult struct {
	Status   int
	Capped   bool
	Envelope *queryengine.DeliveryEnvelope
	Output   string

	fire  tools.ShownFire
	shown func(tools.ShownFire)
}

// print writes the wait's fire. A printed fire goes with the program's result,
// or with the end of job when one printed it; one that could not be printed
// waits for the next wait.
func (r WaitResult) print(ctx context.Context, job string, output io.Writer) error {
	if r.Output == "" {
		return nil
	}
	if _, err := fmt.Fprint(output, r.Output); err != nil {
		tools.ReleaseFires([]tools.ShownFire{r.fire})
		return err
	}
	switch {
	case r.fire.ID == "":
	case job != "":
		tools.LeaveFiresWithJob(context.WithoutCancel(ctx), job, []tools.ShownFire{r.fire})
	case r.shown != nil:
		r.shown(r.fire)
	}
	return nil
}

// Unknown is told of a query that has no answer yet, with what the last look
// says about why.
type Unknown func(queryengine.Undecided)

// SubscribeResult is the outcome of `subscribe <db> "<SELECT>"`.
type SubscribeResult struct {
	Handle      string
	WaitCommand string
	State       queryengine.SubscriptionState
	// Undecided says why the query has no first answer, when it has none.
	Undecided *queryengine.Undecided
}

// ControlResult is the outcome of `subscribe --stop|--pause|--resume|--deliver <handle>`.
type ControlResult struct {
	Handle string
	Op     string
	State  string
}

// Port connects the command program's `wait` and `subscribe`
// builtins to the session's query subscription engine without duplicating
// engine or relation ownership.
type Port interface {
	HasRecordsDB(ctx context.Context) bool
	Preview(ctx context.Context, parsed queryengine.ParsedBuiltin) (queryengine.PreviewResult, error)
	WaitQuery(ctx context.Context, parsed queryengine.ParsedBuiltin, execWait *commandprogram.ExecutionWait, capDuration time.Duration, unknown Unknown) (WaitResult, *sqlshape.Refusal, error)
	WaitHandle(ctx context.Context, handle string, execWait *commandprogram.ExecutionWait, capDuration time.Duration, unknown Unknown) (WaitResult, error)
	Subscribe(ctx context.Context, invocationID string, parsed queryengine.ParsedBuiltin) (SubscribeResult, *sqlshape.Refusal, error)
	SubscribeControl(ctx context.Context, parsed queryengine.ParsedBuiltin) (ControlResult, error)
}

// EnginePort bridges Port onto the shared *queryengine.Engine
// and durable *queryengine.SQLDeliveryArbiter for one recipient session route.
// Handles are globally unique UUIDs bound to the recipient route (never
// per-port counters), and all wait/control operations recheck authority.
type EnginePort struct {
	Engine      *queryengine.Engine
	Arbiter     *queryengine.SQLDeliveryArbiter
	Route       queryengine.RouteContext
	RouteFunc   func(ctx context.Context) (queryengine.RouteContext, error)
	RecordsDB   bool
	Destination string
	// Shown receives each fire a wait printed.
	Shown func(tools.ShownFire)
}

var _ Port = (*EnginePort)(nil)

func (p *EnginePort) currentRoute(ctx context.Context) (queryengine.RouteContext, error) {
	if p.RouteFunc != nil {
		return p.RouteFunc(ctx)
	}
	return p.Route, nil
}

func (p *EnginePort) HasRecordsDB(_ context.Context) bool { return p.RecordsDB }

func (p *EnginePort) Preview(ctx context.Context, parsed queryengine.ParsedBuiltin) (queryengine.PreviewResult, error) {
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

func (p *EnginePort) register(ctx context.Context, in queryengine.RegisterInput) (queryengine.RegisterResult, *sqlshape.Refusal, error) {
	res, refusal, err := p.Engine.Register(ctx, in)
	if errors.Is(err, queryengine.ErrTooManySubscriptions) {
		err = toolrejection.RejectInvalidArguments(policycode.WatchSubscriptionsFull, map[string]any{
			"maximum":                   queryengine.MaxLiveSubscriptions,
			"watch_reclaimable_handles": p.Engine.LiveHandles(in.Route.SessionID),
		})
	}
	return res, refusal, err
}

func (p *EnginePort) WaitQuery(ctx context.Context, parsed queryengine.ParsedBuiltin, execWait *commandprogram.ExecutionWait, capDuration time.Duration, unknown Unknown) (WaitResult, *sqlshape.Refusal, error) {
	if p.Engine == nil || p.Arbiter == nil {
		return WaitResult{}, nil, errors.New("watch engine or delivery arbiter unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return WaitResult{}, nil, err
	}
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return WaitResult{}, nil, queryengine.ErrAuthorityUnavailable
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
		return WaitResult{}, ref, err
	}
	res, err := awaitFire(ctx, offers, func() (WaitResult, bool, error) {
		return p.reserve(ctx, handle)
	}, p.beginWait(handle, unknown, fmt.Sprintf("wait %q %q", parsed.Database, parsed.SQL)), execWait, capDuration)
	// Nobody else can receive from this watch. It has ended already when its
	// condition was met, and a notice such as a changed basis leaves it live. A
	// fire offered as the wait ended has no reader.
	end := p.Engine.Cancel
	if res.Envelope == nil {
		end = p.Engine.Discard
	}
	if endErr := end(context.WithoutCancel(ctx), watchID); endErr != nil {
		slog.WarnContext(ctx, "the watch of a finished wait goes on", "handle", handle, "error", endErr)
	}
	return res, nil, err
}

func (p *EnginePort) WaitHandle(ctx context.Context, handle string, execWait *commandprogram.ExecutionWait, capDuration time.Duration, unknown Unknown) (WaitResult, error) {
	if p.Engine == nil || p.Arbiter == nil {
		return WaitResult{}, errors.New("watch engine or delivery arbiter unavailable")
	}
	offers, unreg := p.Arbiter.RegisterWaiter(handle)
	defer unreg()
	return awaitFire(ctx, offers, func() (WaitResult, bool, error) {
		// Fail closed: the handle must exist, belong to the caller and still be
		// authorized each time a fire is taken.
		route, err := p.currentRoute(ctx)
		if errors.Is(err, queryengine.ErrAuthorityRevoked) {
			return p.unreadable(ctx, handle, err)
		}
		if err != nil {
			return WaitResult{}, false, waitHandleFailure(ctx, handle, err)
		}
		// Asked first, because an ended subscription is not kept after a restart.
		if err := p.drained(ctx, handle, route); err != nil {
			return WaitResult{}, false, err
		}
		_, err = p.Engine.AuthorizeHandle(ctx, route, handle)
		if errors.Is(err, queryengine.ErrAuthorityRevoked) {
			return p.unreadable(ctx, handle, err)
		}
		if err != nil {
			return WaitResult{}, false, waitHandleFailure(ctx, handle, err)
		}
		return p.reserve(ctx, handle)
	}, p.beginWait(handle, unknown, "wait "+handle), execWait, capDuration)
}

// beginWait returns what a wait does before it blocks: it says why the query of
// handle has no answer, when it has none, and returns what the wait is on.
func (p *EnginePort) beginWait(handle string, unknown Unknown, statement string) func() commandprogram.WaitState {
	return func() commandprogram.WaitState {
		if undecided := p.Engine.Undecided(handle); undecided != nil && unknown != nil {
			unknown(*undecided)
		}
		state := commandprogram.WaitState{Statement: statement, Records: true}
		for relation, kinds := range p.Engine.Reads(handle) {
			state.Relations = append(state.Relations, relation)
			state.Workers = state.Workers || recordrelations.AboutWorkers(relation, kinds)
		}
		return state
	}
}

// unreadable tells the end of a subscription whose query its session may no
// longer read. The notice holds no data, so it needs no permission.
func (p *EnginePort) unreadable(ctx context.Context, handle string, cause error) (WaitResult, bool, error) {
	ended, err := p.Engine.EndUnreadable(ctx, p.Route, handle)
	if err != nil {
		return WaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	if !ended {
		return WaitResult{}, false, waitHandleFailure(ctx, handle, cause)
	}
	fire, ok, err := p.Arbiter.Reserve(ctx, handle, p.Route)
	if err != nil {
		return WaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	return p.taken(ctx, handle, p.Route, fire, ok)
}

// waitHandleFailure refuses a handle that names none of the session's
// subscriptions, or one it reads under another view. Any other failure
// says nothing about the handle, whose subscription goes on.
func waitHandleFailure(ctx context.Context, handle string, err error) error {
	switch {
	case errors.Is(err, queryengine.ErrAuthorityUnavailable):
		return projectpaths.RefuseOperandEarly("wait", waitHandleForm, handle, "the handle of a subscription of this session")
	case errors.Is(err, queryengine.ErrAuthorityRevoked):
		slog.WarnContext(ctx, "watch query is no longer readable", "handle", handle, "error", err)
		return projectpaths.RefuseOperandEarly("wait", waitHandleForm, handle, readableHandle)
	case ctx.Err() != nil || toolrejection.AsToolReject(err) != nil:
		return err
	}
	slog.WarnContext(ctx, "watch result could not be read", "handle", handle, "error", err)
	return toolrejection.RejectInvalidArguments(policycode.WatchResultUnreadable, map[string]any{
		"command": "wait", "handle": handle, "watch_permission_unknown": errors.Is(err, queryengine.ErrAuthorityOutage),
	})
}

const (
	waitHandleForm = "wait HANDLE"
	readableHandle = "the handle of a subscription whose records this session may still read"
)

// controlFailure refuses a handle that a change of a subscription cannot use.
// Any other failure says nothing about the handle.
func controlFailure(form, handle string, err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, queryengine.ErrAuthorityUnavailable), errors.Is(err, queryengine.ErrSubscriptionTerminal):
		return projectpaths.RefuseOperandEarly("subscribe", form, handle, "the handle of a subscription of this session that has not ended")
	case errors.Is(err, queryengine.ErrAuthorityRevoked):
		return projectpaths.RefuseOperandEarly("subscribe", form, handle, readableHandle)
	}
	return err
}

// drained refuses a wait on a subscription that ended and has told everything.
func (p *EnginePort) drained(ctx context.Context, handle string, route queryengine.RouteContext) error {
	end, err := p.Arbiter.Drained(ctx, handle, route)
	if err != nil {
		return waitHandleFailure(ctx, handle, err)
	}
	if end == "" {
		return nil
	}
	return toolrejection.RejectInvalidArguments(policycode.WaitHandleDrained, map[string]any{"command": "wait", "handle": handle, "watch_end": string(end)})
}

// reserve holds the next fire of handle for this wait. A refusal leaves it
// waiting.
func (p *EnginePort) reserve(ctx context.Context, handle string) (WaitResult, bool, error) {
	route, err := p.currentRoute(ctx)
	if err != nil {
		return WaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	fire, ok, err := p.Arbiter.Reserve(ctx, handle, route)
	if errors.Is(err, queryengine.ErrVisibilityChanged) {
		if err := p.Engine.ReconsiderFires(ctx, route, handle); err != nil {
			return WaitResult{}, false, waitHandleFailure(ctx, handle, err)
		}
		fire, ok, err = p.Arbiter.Reserve(ctx, handle, route)
		if errors.Is(err, queryengine.ErrVisibilityChanged) {
			// The evaluation that replaces them offers its own.
			return WaitResult{}, false, nil
		}
	}
	if err != nil {
		return WaitResult{}, false, waitHandleFailure(ctx, handle, err)
	}
	return p.taken(ctx, handle, route, fire, ok)
}

// taken returns a held fire as the result of a wait. Without one, the wait goes
// on or learns that nothing is left.
func (p *EnginePort) taken(ctx context.Context, handle string, route queryengine.RouteContext, fire queryengine.Fire, ok bool) (WaitResult, bool, error) {
	if !ok {
		return WaitResult{}, false, p.drained(ctx, handle, route)
	}
	output, err := formatEnvelopeOutput(fire.Envelope)
	if err != nil {
		fire.Release()
		return WaitResult{}, false, err
	}
	shown := tools.ShownFire{ID: fire.ID, Release: fire.Release, LeaveWithJob: func(ctx context.Context, job string) error {
		return p.Arbiter.LeaveWithJob(ctx, fire.ID, job)
	}}
	res := WaitResult{Envelope: &fire.Envelope, Output: output, fire: shown, shown: p.Shown}
	if end := fire.Envelope.TerminalReason; fire.Envelope.Reason == queryengine.DeliveryTerminal && end != queryengine.TerminalCompleted {
		// Reading on to the end of something succeeds, as it does for a file.
		if end != queryengine.TerminalSourceEnded || fire.Envelope.Mode != sqlshape.ModeOccurrence {
			res.Status = 1
		}
	}
	return res, true, nil
}

type beforeBlockKey struct{}

func withBeforeBlock(ctx context.Context, before func(context.Context) error) context.Context {
	return context.WithValue(ctx, beforeBlockKey{}, before)
}

func beforeBlockFrom(ctx context.Context) func(context.Context) error {
	before, _ := ctx.Value(beforeBlockKey{}).(func(context.Context) error)
	return before
}

// awaitFire returns what take reserves, now or after a later offer. It calls
// begin once before it waits for one.
func awaitFire(
	ctx context.Context,
	offers <-chan struct{},
	take func() (WaitResult, bool, error),
	begin func() commandprogram.WaitState,
	execWait *commandprogram.ExecutionWait,
	capDuration time.Duration,
) (WaitResult, error) {
	if res, ok, err := take(); ok || err != nil {
		return res, err
	}
	if before := beforeBlockFrom(ctx); before != nil {
		if err := before(ctx); err != nil {
			return WaitResult{}, err
		}
	}
	state := begin()
	limited, release := ctx, func() bool { return false }
	if capDuration > 0 {
		limited, release = execWait.Expire(ctx, execWait.Now().Add(capDuration), state.Statement)
	}
	defer release()
	unblock, err := execWait.Block(ctx, state)
	if err != nil {
		return WaitResult{}, err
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
				// A fire may have come together with the limit.
				if res, ok, err := take(); ok || err != nil {
					return res, err
				}
				return WaitResult{Status: 124, Capped: true}, nil
			}
			return WaitResult{}, ctx.Err()
		}
	}
}

func (p *EnginePort) Subscribe(ctx context.Context, invocationID string, parsed queryengine.ParsedBuiltin) (SubscribeResult, *sqlshape.Refusal, error) {
	if p.Engine == nil {
		return SubscribeResult{}, nil, errors.New("watch engine unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return SubscribeResult{}, nil, err
	}
	if route.SessionID == "" || route.OwnerID == "" || route.VisibilityFingerprint == "" {
		return SubscribeResult{}, nil, queryengine.ErrAuthorityUnavailable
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
			return SubscribeResult{}, nil, projectpaths.RefuseOperandEarly("subscribe", "--expires TIME", parsed.Expires, queryengine.ExpiryForm)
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
		return SubscribeResult{}, ref, err
	}
	return SubscribeResult{
		Handle:      res.Handle,
		WaitCommand: "wait " + res.Handle,
		State:       res.State,
		Undecided:   res.Undecided,
	}, nil, nil
}

func (p *EnginePort) SubscribeControl(ctx context.Context, parsed queryengine.ParsedBuiltin) (ControlResult, error) {
	if p.Engine == nil {
		return ControlResult{}, errors.New("watch engine unavailable")
	}
	route, err := p.currentRoute(ctx)
	if err != nil {
		return ControlResult{}, err
	}
	switch parsed.ControlOp {
	case "stop":
		if err := controlFailure("subscribe --stop HANDLE", parsed.Handle, p.Engine.CancelForRoute(ctx, route, parsed.Handle)); err != nil {
			return ControlResult{}, err
		}
		return ControlResult{Handle: parsed.Handle, Op: "stop", State: string(queryengine.StateTerminal)}, nil
	case "pause":
		if err := controlFailure("subscribe --pause HANDLE", parsed.Handle, p.Engine.PauseForRoute(ctx, route, parsed.Handle)); err != nil {
			return ControlResult{}, err
		}
		return ControlResult{Handle: parsed.Handle, Op: "pause", State: "paused"}, nil
	case "resume":
		if err := controlFailure("subscribe --resume HANDLE", parsed.Handle, p.Engine.ResumeForRoute(ctx, route, parsed.Handle)); err != nil {
			return ControlResult{}, err
		}
		return ControlResult{Handle: parsed.Handle, Op: "resume", State: string(queryengine.StateArmed)}, nil
	case "deliver":
		if err := controlFailure("subscribe --deliver collect|wake HANDLE", parsed.Handle, p.Engine.SetDeliveryModeForRoute(ctx, route, parsed.Handle, parsed.Deliver)); err != nil {
			return ControlResult{}, err
		}
		return ControlResult{Handle: parsed.Handle, Op: "deliver", State: string(parsed.Deliver)}, nil
	}
	return ControlResult{}, fmt.Errorf("subscribe has no change %q", parsed.ControlOp)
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
