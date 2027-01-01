package queryengine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// RegisterInput carries the parameters to register a query subscription.
type RegisterInput struct {
	WatchID      string
	Handle       string
	InvocationID string
	Route        RouteContext
	Request      sqlshape.AnalyzeRequest
	Repeat       bool
	DeliveryMode DeliveryMode
	ExpiresAt    time.Time
	Standing     bool
}

// RegisterResult is returned after registration and initial reconciliation commit.
type RegisterResult struct {
	WatchID  string
	Handle   string
	State    SubscriptionState
	Fires    []DeliveryEnvelope
	Replayed bool
	Analysis *sqlshape.Analysis
	DueAt    *time.Time
	// Undecided says why there is no first answer, when there is none.
	Undecided *Undecided
}

func (s *Subscription) registration() RegisterResult {
	return RegisterResult{
		WatchID: s.WatchID, Handle: s.Handle, State: s.State,
		Analysis: s.Analysis, DueAt: s.DueAt, Undecided: s.undecided,
	}
}

// ErrEvidenceExpired is returned when reading kept rows whose lifetime ended.
var ErrEvidenceExpired = errors.New("evidence_expired")

// Engine is the one shared query subscription engine for agent wait/subscribe
// builtins and standing watches. It admits, ends and restores subscriptions; when
// they evaluate, what they answer and how that is told have parts of their own.
type Engine struct {
	bootID        string
	clock         watch.Clock
	store         DurableStore
	onDeliverWake func(sessionID string)

	live        *roster
	authority   authority
	evaluations *evaluations
	deliveries  *deliveries
}

// Config configures a new Engine.
type Config struct {
	BootID            string
	Clock             watch.Clock
	Deadlines         *watch.DeadlineHeap
	Catalog           sqlshape.CatalogView
	Evaluator         SourceEvaluator
	KeyProvider       HostKeyProvider
	Store             DurableStore
	Arbiter           PresentationArbiter
	LiveRouteResolver func(ctx context.Context, sub *Subscription) (RouteContext, error)
	// OnScheduled is called when work or a deadline was added outside a step. It
	// must not block or call the engine.
	OnScheduled func()
	// OnDeliverWake is called when a subscription of the session starts to wake
	// it, for the fires it already has.
	OnDeliverWake func(sessionID string)
}

// NewEngine creates a query subscription engine.
func NewEngine(cfg Config) *Engine {
	clk := cfg.Clock
	if clk == nil {
		clk = watch.RealClock{}
	}
	heap := cfg.Deadlines
	if heap == nil {
		heap = watch.NewDeadlineHeap()
	}
	boot := cfg.BootID
	if boot == "" {
		boot = fmt.Sprintf("boot-%d", clk.Now().UnixNano())
	}
	var retained RetainedBodyStore
	if cfg.Store != nil {
		retained = cfg.Store.Retained()
	}
	scheduled, lookAgain := cfg.OnScheduled, func(string) {}
	if scheduled == nil {
		scheduled = func() {}
	}
	if cfg.Arbiter != nil {
		lookAgain = cfg.Arbiter.LookAgain
	}
	live := newRoster(clk, heap, scheduled, lookAgain)
	reach := authority{evaluator: cfg.Evaluator, catalog: cfg.Catalog, resolve: cfg.LiveRouteResolver}
	fires := fireBuilder{bootID: boot, clock: clk, catalog: cfg.Catalog}
	offers := &deliveries{
		live: live, authority: reach, fires: fires,
		store: cfg.Store, retained: retained, arbiter: cfg.Arbiter,
	}
	if cfg.Arbiter != nil {
		cfg.Arbiter.OnRelease(live.collectAgain)
	}
	return &Engine{
		bootID: boot, clock: clk, store: cfg.Store, onDeliverWake: cfg.OnDeliverWake,
		live: live, authority: reach, deliveries: offers,
		evaluations: &evaluations{
			live: live, authority: reach, fires: fires, deliveries: offers,
			store: cfg.Store, keyProvider: cfg.KeyProvider,
		},
	}
}

// Now reads the clock that decides when subscriptions expire and come due.
func (e *Engine) Now() time.Time { return e.clock.Now() }

// Register admits, takes the atomic watermark + retention pin (plus observed
// handshake) and looks once. A look that gives no answer leaves the subscription
// registered; a later one gives it. A second call for an invocation gets the
// answer of the first.
func (e *Engine) Register(ctx context.Context, in RegisterInput) (RegisterResult, *sqlshape.Refusal, error) {
	if in.InvocationID == "" {
		return e.register(ctx, in)
	}
	key := invocationKey(in.Route.SessionID, in.InvocationID)
	for {
		own, running, left := e.live.claim(key)
		if left != nil {
			left.Replayed = true
			return *left, nil, nil
		}
		if own != nil {
			own.givenUp = true
			defer e.live.registered(key, own)
			own.result, own.refusal, own.err = e.register(ctx, in)
			own.givenUp = own.err != nil && ctx.Err() != nil
			return own.result, own.refusal, own.err
		}
		select {
		case <-ctx.Done():
			return RegisterResult{}, nil, ctx.Err()
		case <-running.done:
		}
		if !running.givenUp {
			res := running.result
			res.Replayed, res.Fires = running.err == nil && running.refusal == nil, nil
			return res, running.refusal, running.err
		}
	}
}

func (e *Engine) register(ctx context.Context, in RegisterInput) (RegisterResult, *sqlshape.Refusal, error) {
	if e.authority.evaluator == nil {
		return RegisterResult{}, nil, errors.New("source evaluator is nil")
	}

	// Admission (three separate judgments).
	req := in.Request
	req.Standing = in.Standing
	auth, err := e.authority.evaluator.Authorize(ctx, in.Route, req)
	if err != nil {
		refusal, err := refusedEvaluation(err)
		return RegisterResult{}, refusal, err
	}
	analysis, refusal := sqlshape.Analyze(req, e.authority.catalog, auth)
	if refusal != nil {
		return RegisterResult{}, refusal, nil
	}
	// The request is kept as it was analyzed, with the mode it left open.
	req.Mode = analysis.Mode
	req.Saved = savedStatement(auth, analysis)

	deliveryMode := in.DeliveryMode
	if deliveryMode == "" {
		deliveryMode = DeliverWake
	}
	now := e.clock.Now()
	sub := &Subscription{
		WatchID:       in.WatchID,
		Handle:        in.Handle,
		InvocationID:  in.InvocationID,
		Route:         in.Route,
		Request:       req,
		Analysis:      analysis,
		StatementHash: StatementHash(req.Database, analysis.NormalizedSQL, analysis.Mode, req.Params, req.Attached),
		Repeat:        in.Repeat,
		DeliveryMode:  deliveryMode,
		ExpiresAt:     in.ExpiresAt,
		Standing:      in.Standing,
		State:         StateReconciling,
		Registering:   true,
		Position:      NewPositionVector(),
		LastBootID:    e.bootID,
		AnchorTime:    now,
		Armed:         true,
		Baseline:      Baseline{Rows: RowMultiset{}, Keyed: KeyedMap{}},
	}

	watermark, err := e.authority.evaluator.OpenWatermark(ctx, in.Route, req, analysis)
	if err != nil {
		return RegisterResult{}, nil, err
	}
	defer func() { _ = watermark.Close() }()

	position, mark, err := watermark.Read(ctx)
	if err != nil {
		return RegisterResult{}, nil, err
	}
	sub.startAt(position, mark)

	// Findable from here, so an advance during the first evaluation is not missed.
	e.live.mu.Lock()
	e.live.addLocked(sub)
	e.live.mu.Unlock()

	fires, evalRefusal, evalErr := e.evaluations.initial(ctx, sub)
	if evalRefusal != nil || evalErr != nil {
		e.live.forget(sub)
		return RegisterResult{}, evalRefusal, evalErr
	}

	// The subscription is first stored with its first answer, so whatever ends the
	// registration before leaves nothing that a restart could bring back.
	ended := func() error { return e.live.withdrawn(sub) }
	if e.store != nil {
		err = e.store.RegisterAtomic(ctx, sub, fires, ended)
	} else {
		err = ended()
	}
	if err != nil {
		e.live.forget(sub)
		return RegisterResult{}, nil, err
	}
	e.live.mu.Lock()
	sub.Registering = false
	if sub.State == StateTerminal {
		e.live.unscheduleLocked(sub.WatchID)
	}
	if !sub.ExpiresAt.IsZero() && sub.State != StateTerminal {
		e.live.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
	}
	if sub.DueAt != nil && sub.State != StateTerminal {
		e.live.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	}
	res := sub.registration()
	e.live.mu.Unlock()
	e.live.scheduled()

	e.deliveries.offer(ctx, sub, fires...)

	res.Fires = fires
	return res, nil, nil
}

// Cancel persists terminal state atomically before mutating in-memory state
// so a restart can never reactivate a canceled watch.
func (e *Engine) Cancel(ctx context.Context, watchID string) error {
	e.live.mu.Lock()
	sub, ok := e.live.byID[watchID]
	if !ok || sub.State == StateTerminal {
		e.live.mu.Unlock()
		return nil
	}
	e.live.endRegistrationLocked(sub, TerminalCanceled)
	e.live.mu.Unlock()

	if e.store != nil {
		err := e.store.CancelAtomic(ctx, watchID, TerminalCanceled)
		if errors.Is(err, ErrSubscriptionGone) {
			e.live.forget(sub)
			return nil
		}
		if e.live.adoptStoredEnd(sub, err) {
			return nil
		}
		if err != nil {
			return err
		}
	}

	e.live.mu.Lock()
	e.live.terminateLocked(sub, TerminalCanceled)
	e.live.mu.Unlock()
	e.live.collectAgain(sub.Route.SessionID)
	return nil
}

// Discard ends a watch that nobody reads any more and takes back everything it
// would still tell, also what was offered.
func (e *Engine) Discard(ctx context.Context, watchID string) error {
	if err := e.Cancel(ctx, watchID); err != nil {
		return err
	}
	if e.store != nil {
		if err := e.store.Discard(ctx, watchID); err != nil {
			return err
		}
	}
	e.live.mu.Lock()
	sub := e.live.byID[watchID]
	e.live.mu.Unlock()
	if sub != nil {
		e.live.forget(sub)
		e.deliveries.forgetWithdrawn(ctx, sub)
	}
	return nil
}

// NextStep returns when the engine next has work, or false when only an advance,
// a registration or the end of an evaluation can bring it any.
func (e *Engine) NextStep() (time.Time, bool) { return e.live.nextStep() }

// Subscription returns the subscription by ID.
func (e *Engine) Subscription(watchID string) (*Subscription, bool) { return e.live.byWatch(watchID) }

// Undecided says why the last look of a subscription gave no answer. It is nil
// when it gave one, and before the first look after a restart.
func (e *Engine) Undecided(handle string) *Undecided {
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	if sub := e.live.byHandle[handle]; sub != nil && sub.State != StateTerminal {
		return sub.undecided
	}
	return nil
}

// Reads names the relations that the query of a live subscription reads, each
// with the kinds it is bound to, if any.
func (e *Engine) Reads(handle string) map[string][]string {
	reads := map[string][]string{}
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	if sub := e.live.byHandle[handle]; sub != nil && sub.Analysis != nil {
		for _, relation := range sub.Analysis.ReadRelations {
			reads[relation] = slices.Clone(sub.Analysis.FixedKinds[relation])
		}
	}
	return reads
}

// LiveHandles lists the live subscriptions of a session in the order they began.
func (e *Engine) LiveHandles(sessionID string) []string { return e.live.liveHandles(sessionID) }

// ForgetSession drops the subscriptions of a deleted session.
func (e *Engine) ForgetSession(sessionID string) { e.live.forgetSession(sessionID) }

// SignalHostAdvance signals one durable advance of a table in the host store.
func (e *Engine) SignalHostAdvance(row db.WakeWorkRow) {
	e.SignalAdvance(AdvanceEvent{
		Kind:      AdvanceData,
		ProjectID: row.ProjectID,
		Store:     StoreKey{Database: HostStoreDatabase, Store: row.Store, Table: row.Table},
	})
}

// SignalAdvance has the live subscriptions that read a source look again. Each
// of them owes at most one look.
func (e *Engine) SignalAdvance(ev AdvanceEvent) {
	if e.live.markAdvanced(ev) {
		e.live.scheduled()
	}
}

// StepDueDeadlines pops due subscription deadlines and expirations from the
// shared DeadlineHeap and schedules them.
func (e *Engine) StepDueDeadlines(ctx context.Context) int {
	now := e.clock.Now()
	due := e.live.deadlines.PopDue(now)
	triggered := 0
	for _, entry := range due {
		switch entry.Key.Kind {
		case watch.KindWatchExpiry:
			e.live.mu.Lock()
			sub, ok := e.live.byID[entry.Key.ID]
			if ok && sub.State != StateTerminal {
				e.live.mu.Unlock()
				if !e.deliveries.end(ctx, sub, TerminalExpired) {
					e.live.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, now.Add(retryDelays[len(retryDelays)-1]))
					continue
				}
				triggered++
				continue
			}
			e.live.mu.Unlock()
		case watch.KindSubscriptionDue:
			e.live.mu.Lock()
			if sub, ok := e.live.byID[entry.Key.ID]; ok && sub.State != StateTerminal {
				sub.Pending.Eval = true
				sub.Pending.DueReached = true
				triggered++
			}
			e.live.mu.Unlock()
		case watch.KindSubscriptionDelivery:
			e.deliveries.retry(ctx, entry.Key.ID)
			triggered++
		}
	}
	return triggered
}

// StartEvaluations starts the evaluations whose turn it is and returns, so a
// slow statement holds up no other session. The end of one calls OnScheduled.
func (e *Engine) StartEvaluations(ctx context.Context, running *sync.WaitGroup) {
	for _, sub := range e.live.takeTurns() {
		running.Go(func() {
			e.takeTurn(ctx, sub)
			e.live.scheduled()
		})
	}
}

func (e *Engine) takeTurn(ctx context.Context, sub *Subscription) {
	defer e.live.endTurn(sub)
	if e.admitRestored(ctx, sub.WatchID) {
		e.evaluations.run(ctx, sub.WatchID)
	}
}

// AuthorizeHandle verifies that handle exists, belongs to caller's positive
// SessionID and OwnerID, has a non-empty VisibilityFingerprint, and still
// passes current Authorize + sqlshape.Analyze checks.
func (e *Engine) AuthorizeHandle(ctx context.Context, caller RouteContext, handle string) (*Subscription, error) {
	if caller.SessionID == "" || caller.OwnerID == "" || caller.VisibilityFingerprint == "" {
		return nil, ErrAuthorityUnavailable
	}
	e.live.mu.Lock()
	sub, ok := e.live.byHandle[handle]
	if !ok || sub == nil {
		e.live.mu.Unlock()
		return nil, ErrAuthorityUnavailable
	}
	if sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.live.mu.Unlock()
		return nil, ErrAuthorityUnavailable
	}
	req := sub.Request
	e.live.mu.Unlock()

	liveRoute, lErr := e.authority.route(ctx, sub)
	if lErr != nil {
		return nil, lErr
	}
	if liveRoute.SessionID != caller.SessionID || liveRoute.OwnerID != caller.OwnerID ||
		liveRoute.VisibilityFingerprint == "" || liveRoute.VisibilityFingerprint != caller.VisibilityFingerprint {
		return nil, fmt.Errorf("%w: the caller reads under another visibility", ErrAuthorityRevoked)
	}

	if _, err := e.authority.readmit(ctx, liveRoute, req); err != nil {
		if !errors.Is(err, errInvalidStatement) {
			return nil, err
		}
		if err := e.deliveries.endAndOffer(ctx, sub, TerminalSQLError); err != nil {
			return nil, err
		}
	}
	return sub, nil
}

// EndUnreadable settles a subscription of caller whose query it may no longer
// read: a live one ends, one that had ended loses what it still owes, and either
// owes a notice of that, which holds no data. It returns false when the query is
// readable.
func (e *Engine) EndUnreadable(ctx context.Context, caller RouteContext, handle string) (bool, error) {
	e.live.mu.Lock()
	sub := e.live.byHandle[handle]
	if sub == nil || caller.SessionID == "" || sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.live.mu.Unlock()
		return false, ErrAuthorityUnavailable
	}
	e.live.mu.Unlock()
	route, err := e.authority.route(ctx, sub)
	if err == nil {
		_, err = e.authority.readmit(ctx, route, sub.Request)
	}
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, ErrAuthorityRevoked) {
		return false, err
	}
	reason := statementEnd(err)
	notice, err := e.deliveries.storeEnd(ctx, sub, reason)
	if err != nil {
		return false, err
	}
	if notice == nil && e.store != nil {
		e.live.mu.Lock()
		owed := e.deliveries.fires.terminalNotice(sub, reason)
		e.live.mu.Unlock()
		replaced, err := e.store.ReplaceUnreadable(ctx, owed)
		if err != nil {
			return false, err
		}
		if replaced {
			e.deliveries.forgetWithdrawn(ctx, sub)
			notice = &owed
		}
	}
	if notice != nil {
		e.deliveries.offer(ctx, sub, *notice)
	}
	return true, nil
}

// ReconsiderFires replaces the waiting fires of handle that its reader may no
// longer see as they are: a live subscription evaluates again, and one that is
// paused or has ended says that its basis changed.
func (e *Engine) ReconsiderFires(ctx context.Context, reader RouteContext, handle string) error {
	sub, err := e.AuthorizeHandle(ctx, reader, handle)
	if err != nil {
		return err
	}
	if e.store != nil && e.live.takePausedTurn(sub) {
		defer e.live.scheduled()
		defer e.live.endTurn(sub)
		return e.deliveries.takeBackPaused(ctx, sub, reader)
	}
	if e.live.reconsider(sub) || e.store == nil {
		return nil
	}
	fires, release, err := e.deliveries.stale(ctx, sub.WatchID, reader.VisibilityFingerprint)
	defer release()
	if err != nil {
		return err
	}
	for _, env := range fires {
		if err := e.store.ReplaceFireWithNotice(ctx, basisChangedInPlace(env, reader)); err != nil {
			return err
		}
	}
	if len(fires) > 0 {
		// Another wait may have asked before the notice took the place of the fire.
		e.live.lookAgain(handle)
	}
	e.live.collectAgain(reader.SessionID)
	return nil
}

// ReconsiderVisibility evaluates again every subscription whose reader sees
// more or less than at its last evaluation. A wider view may already hold the
// answer, and no data advance would tell.
func (e *Engine) ReconsiderVisibility(ctx context.Context) {
	e.live.mu.Lock()
	var live []*Subscription
	for _, id := range e.live.order {
		if sub := e.live.byID[id]; sub != nil && sub.State != StateTerminal {
			live = append(live, sub)
		}
	}
	e.live.mu.Unlock()
	changed := false
	for _, sub := range live {
		route, err := e.authority.route(ctx, sub)
		e.live.mu.Lock()
		// An unreadable authority is settled by the evaluation, which retries it.
		if err != nil || route.VisibilityFingerprint != sub.Route.VisibilityFingerprint {
			sub.Pending.Eval = true
			changed = true
		}
		e.live.mu.Unlock()
	}
	if changed {
		e.live.scheduled()
	}
}

// CancelForRoute cancels a subscription by handle ONLY if caller owns it.
func (e *Engine) CancelForRoute(ctx context.Context, caller RouteContext, handle string) error {
	if caller.SessionID == "" || caller.OwnerID == "" {
		return ErrAuthorityUnavailable
	}
	e.live.mu.Lock()
	sub, ok := e.live.byHandle[handle]
	if !ok || sub == nil || sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.live.mu.Unlock()
		return ErrAuthorityUnavailable
	}
	watchID := sub.WatchID
	e.live.mu.Unlock()
	return e.Cancel(ctx, watchID)
}

// PauseForRoute stops the evaluations of a live subscription owned by caller. It
// keeps its place, so nothing that changes meanwhile is lost.
func (e *Engine) PauseForRoute(ctx context.Context, caller RouteContext, handle string) error {
	if caller.SessionID == "" || caller.OwnerID == "" {
		return ErrAuthorityUnavailable
	}
	e.live.mu.Lock()
	sub, ok := e.live.byHandle[handle]
	owned := ok && sub.State != StateTerminal && sub.Route.SessionID == caller.SessionID && sub.Route.OwnerID == caller.OwnerID
	e.live.mu.Unlock()
	if !owned {
		return ErrAuthorityUnavailable
	}
	return e.setPaused(ctx, sub, true)
}

// ResumeForRoute resumes a paused subscription owned by caller after rechecking
// authority, and schedules one evaluation.
func (e *Engine) ResumeForRoute(ctx context.Context, caller RouteContext, handle string) error {
	sub, err := e.AuthorizeHandle(ctx, caller, handle)
	if err != nil {
		return err
	}
	e.live.mu.Lock()
	ended := sub.State == StateTerminal
	e.live.mu.Unlock()
	if ended {
		return ErrSubscriptionTerminal
	}
	if err := e.setPaused(ctx, sub, false); err != nil {
		return err
	}
	e.live.scheduled()
	return nil
}

func (e *Engine) setPaused(ctx context.Context, sub *Subscription, paused bool) error {
	if e.store != nil {
		if err := e.store.SetPaused(ctx, sub.WatchID, paused); err != nil {
			return err
		}
	}
	e.live.mu.Lock()
	defer e.live.mu.Unlock()
	sub.Paused = paused
	if !paused {
		sub.Pending.Eval = true
	} else {
		// A wait may count on the next look to replace a fire of another view.
		e.live.lookAgain(sub.Handle)
	}
	return nil
}

// SetDeliveryModeForRoute updates delivery_mode ("collect" or "wake") for a
// live subscription owned by caller.
func (e *Engine) SetDeliveryModeForRoute(ctx context.Context, caller RouteContext, handle string, deliveryMode DeliveryMode) error {
	if !deliveryMode.Valid() {
		return fmt.Errorf("invalid delivery mode %q", deliveryMode)
	}
	if caller.SessionID == "" || caller.OwnerID == "" {
		return ErrAuthorityUnavailable
	}
	e.live.mu.Lock()
	sub, ok := e.live.byHandle[handle]
	if !ok || sub == nil || sub.State == StateTerminal || sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.live.mu.Unlock()
		return ErrAuthorityUnavailable
	}
	e.live.mu.Unlock()

	if e.store != nil {
		if err := e.store.SetDeliveryMode(ctx, sub.WatchID, deliveryMode); err != nil {
			return err
		}
	}
	e.live.mu.Lock()
	sub.DeliveryMode = deliveryMode
	e.live.mu.Unlock()
	if deliveryMode == DeliverWake && e.onDeliverWake != nil {
		e.onDeliverWake(caller.SessionID)
	}
	return nil
}
