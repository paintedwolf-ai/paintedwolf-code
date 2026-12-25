package queryengine

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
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
}

// PreviewResult is the structured output of --preview.
type PreviewResult struct {
	Admitted          bool                     `json:"admitted"`
	Refusal           *sqlshape.Refusal        `json:"refusal,omitempty"`
	ReadRelations     []string                 `json:"read_relations,omitempty"`
	PositionStores    []StoreKey               `json:"position_stores,omitempty"`
	EffectiveRoute    string                   `json:"effective_route,omitempty"`
	Mode              sqlshape.Mode            `json:"mode,omitempty"`
	HoldsNow          *bool                    `json:"holds_now,omitempty"`
	RowCount          int                      `json:"row_count,omitempty"`
	KeyCount          int                      `json:"key_count,omitempty"`
	BacklogSize       int64                    `json:"backlog_size,omitempty"`
	DueAt             *time.Time               `json:"due_at,omitempty"`
	Complete          bool                     `json:"complete"`
	IncompleteReason  string                   `json:"incomplete_reason,omitempty"`
	FixedKinds        map[string][]string      `json:"fixed_kinds,omitempty"`
	KnownKeys         map[string]bool          `json:"known_keys,omitempty"`
	SinceOptions      []sqlshape.Since         `json:"since_options,omitempty"`
	RootID            string                   `json:"root_id,omitempty"`
	BaselineID        string                   `json:"baseline_id,omitempty"`
	IncludedResults   []string                 `json:"included_results,omitempty"`
	Inputs            []sqlshape.RevisionInput `json:"inputs,omitempty"`
	TransientCoalesce bool                     `json:"transient_coalesce,omitempty"`
	KeyStability      sqlshape.KeyStability    `json:"key_stability,omitempty"`
	DuplicateOf       string                   `json:"duplicate_of,omitempty"`
}

// ErrEvidenceExpired is returned when reading kept rows whose lifetime ended.
var ErrEvidenceExpired = errors.New("evidence_expired")

// Subscription holds the durable and runtime state of one query subscription.
type Subscription struct {
	WatchID       string
	Handle        string
	InvocationID  string
	Route         RouteContext
	Request       sqlshape.AnalyzeRequest
	Analysis      *sqlshape.Analysis
	StatementHash string
	Repeat        bool
	DeliveryMode  DeliveryMode
	ExpiresAt     time.Time
	Standing      bool
	State         SubscriptionState
	Terminal      TerminalReason
	// Paused holds back evaluations and leaves the state as it was.
	Paused bool
	// Full holds back evaluations while the session has too much unread.
	Full bool

	// Committed evaluation state.
	Position             PositionVector
	Complete             bool
	VisibilityGeneration int64
	CatalogVersion       int64
	LastEvalID           int64
	LastBootID           string
	AnchorTime           time.Time // registration or last fire, from which "elapsed" counts
	LastFiredMono        *time.Duration
	DueAt                *time.Time

	// Mode-specific committed state.
	Armed            bool
	Multiset         RowMultiset
	Keyed            KeyedMap
	ResultDigest     [32]byte
	OccurrenceEpoch  string
	ExaminedThrough  int64
	DeliveredThrough int64
	PendingOccRows   []Row // examined, undelivered eligible occurrences

	// Contention & error tracking.
	ConsecutiveSQLFailures int
	Contended              bool
	ContentionRetryIdx     int
	exceededLimit          string // the budget that ends the subscription
	RetryAt                time.Time

	// Pending evaluation.
	evaluating        bool // has its turn now
	Registering       bool // serializes initial reconciling eval against StepScheduler
	PendingEval       bool
	PendingVisReason  VisibilityReason
	PendingNewRoute   *RouteContext
	PendingCatalogVer int64
	PendingDueReached bool

	// Unreadable says why the stored state did not decode.
	Unreadable error
	// Undelivered holds fires that could not be offered, oldest first.
	Undelivered     []DeliveryEnvelope
	EvaluationCount int64
}

// Engine is the one shared query subscription engine for agent wait/subscribe
// builtins and standing watches.
type Engine struct {
	mu                sync.Mutex
	bootID            string
	clock             watch.Clock
	deadlines         *watch.DeadlineHeap
	catalog           sqlshape.CatalogView
	evaluator         SourceEvaluator
	keyProvider       HostKeyProvider
	store             DurableStore
	retained          RetainedBodyStore
	arbiter           PresentationArbiter
	liveRouteResolver func(ctx context.Context, sub *Subscription) (RouteContext, error)
	onDelivery        func(DeliveryEnvelope) error
	onScheduled       func()
	onDeliverWake     func(sessionID string)

	subsByID     map[string]*Subscription
	subsByHandle map[string]*Subscription
	byInvocation map[string]string // session+invocation -> watchID
	order        []string          // live subscriptions in the order they take turns
	nextTurn     int
	evalSeq      int64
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
	OnDelivery        func(DeliveryEnvelope) error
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
	e := &Engine{
		bootID:            boot,
		clock:             clk,
		deadlines:         heap,
		catalog:           cfg.Catalog,
		evaluator:         cfg.Evaluator,
		keyProvider:       cfg.KeyProvider,
		store:             cfg.Store,
		retained:          retained,
		arbiter:           cfg.Arbiter,
		liveRouteResolver: cfg.LiveRouteResolver,
		onDelivery:        cfg.OnDelivery,
		onScheduled:       cfg.OnScheduled,
		onDeliverWake:     cfg.OnDeliverWake,
		subsByID:          map[string]*Subscription{},
		subsByHandle:      map[string]*Subscription{},
		byInvocation:      map[string]string{},
	}
	if cfg.Arbiter != nil {
		cfg.Arbiter.OnRelease(e.collectAgain)
	}
	return e
}

// Preview runs admission and one evaluation without registering state or
// earning credit.
func (e *Engine) Preview(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (PreviewResult, error) {
	if e.evaluator == nil {
		return PreviewResult{}, errors.New("source evaluator is nil")
	}
	auth, err := e.evaluator.Authorize(ctx, route, req)
	if err != nil {
		refusal, err := refusedEvaluation(err)
		return PreviewResult{Refusal: refusal}, err
	}
	analysis, refusal := sqlshape.Analyze(req, e.catalog, auth)
	if refusal != nil {
		return PreviewResult{
			Admitted: false,
			Refusal:  refusal,
		}, nil
	}

	stmtHash := StatementHashWithDB(req.Database, analysis.NormalizedSQL, analysis.Mode, req.Params, req.Attached)
	tempSub := &Subscription{
		WatchID:       "preview",
		Handle:        "preview",
		Route:         route,
		Request:       req,
		Analysis:      analysis,
		StatementHash: stmtHash,
		AnchorTime:    e.clock.Now(),
	}
	snap, evalErr := e.evaluator.Evaluate(ctx, route, tempSub)
	if evalErr != nil {
		refusal, err := refusedEvaluation(evalErr)
		if err != nil {
			return PreviewResult{}, err
		}
		return PreviewResult{Refusal: refusal}, nil
	}

	stores := make([]StoreKey, 0, len(analysis.RevisionInputs))
	for _, inp := range analysis.RevisionInputs {
		stores = append(stores, StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table})
	}
	res := PreviewResult{
		Admitted:         true,
		ReadRelations:    analysis.ReadRelations,
		PositionStores:   stores,
		EffectiveRoute:   route.Role,
		Mode:             analysis.Mode,
		Complete:         snap.Complete,
		IncompleteReason: snap.IncompleteReason,
		FixedKinds:       analysis.FixedKinds,
		RootID:           route.RootID,
		BaselineID:       route.BaselineID,
		IncludedResults:  route.IncludedResults,
		Inputs:           analysis.RevisionInputs,
		KeyStability:     analysis.KeyStability,
	}
	if analysis.Mode == sqlshape.ModeSatisfied {
		holds := snap.decides() && len(snap.Rows) > 0
		res.HoldsNow = &holds
		res.TransientCoalesce = true
	} else if analysis.Mode == sqlshape.ModeChange {
		res.RowCount = len(snap.Rows)
		res.KeyCount = len(snap.Rows)
	} else if analysis.Mode == sqlshape.ModeOccurrence {
		res.RowCount = len(snap.Rows)
		res.SinceOptions = []sqlshape.Since{sqlshape.SinceStart, sqlshape.SinceRetained}
		for _, rel := range analysis.ReadRelations {
			if spec, ok := e.catalog.LookupRelation("main", rel); ok && spec.SupportsSinceOpen {
				res.SinceOptions = append(res.SinceOptions, sqlshape.SinceOpen)
				break
			}
		}
		if snap.LatestOccurrenceSeq >= snap.OldestRetainedSeq && snap.OldestRetainedSeq > 0 {
			res.BacklogSize = snap.LatestOccurrenceSeq - snap.OldestRetainedSeq + 1
		}
	}

	if analysis.HasClockInput {
		if dueAt, ok := ComputeDueTime(analysis.ClockComparisons, snap.ClockRows, snap.NextGeneratedDue, snap.WallClock, snap.MonoClock, tempSub.AnchorTime); ok {
			res.DueAt = &dueAt
		}
	}
	if known, kErr := e.evaluator.CheckKnownKeys(ctx, route, req, analysis); kErr == nil && len(known) > 0 {
		res.KnownKeys = known
	}

	// Duplicate detection: identical normalized condition + typed params + owner + route.
	e.mu.Lock()
	for _, existing := range e.subsByID {
		if existing.State == StateTerminal {
			continue
		}
		if existing.StatementHash == stmtHash &&
			existing.Route.OwnerID == route.OwnerID &&
			existing.Route.VisibilityFingerprint == route.VisibilityFingerprint {
			res.DuplicateOf = existing.Handle
			break
		}
	}
	e.mu.Unlock()

	return res, nil
}

// Now reads the clock that decides when subscriptions expire and come due.
func (e *Engine) Now() time.Time { return e.clock.Now() }

// Register admits, takes the atomic watermark + retention pin (plus observed
// handshake), runs the initial reconciling evaluation, and commits armed or
// waiting_for_completeness.
func (e *Engine) Register(ctx context.Context, in RegisterInput) (RegisterResult, *sqlshape.Refusal, error) {
	if e.evaluator == nil {
		return RegisterResult{}, nil, errors.New("source evaluator is nil")
	}

	// Idempotent retry on same invocation identity.
	if in.InvocationID != "" {
		e.mu.Lock()
		if existingID, ok := e.byInvocation[invocationKey(in.Route.SessionID, in.InvocationID)]; ok {
			if sub, exists := e.subsByID[existingID]; exists {
				res := RegisterResult{
					WatchID:  sub.WatchID,
					Handle:   sub.Handle,
					State:    sub.State,
					Replayed: true,
					Analysis: sub.Analysis,
					DueAt:    sub.DueAt,
				}
				e.mu.Unlock()
				return res, nil, nil
			}
		}
		e.mu.Unlock()
	}

	// Admission (three separate judgments).
	req := in.Request
	req.Standing = in.Standing
	auth, err := e.evaluator.Authorize(ctx, in.Route, req)
	if err != nil {
		refusal, err := refusedEvaluation(err)
		return RegisterResult{}, refusal, err
	}
	analysis, refusal := sqlshape.Analyze(req, e.catalog, auth)
	if refusal != nil {
		return RegisterResult{}, refusal, nil
	}
	// The request is kept as it was analyzed, with the mode it left open.
	req.Mode = analysis.Mode

	deliveryMode := in.DeliveryMode
	if deliveryMode == "" {
		deliveryMode = DeliverWake
	}
	now := e.clock.Now()
	sub := &Subscription{
		WatchID:        in.WatchID,
		Handle:         in.Handle,
		InvocationID:   in.InvocationID,
		Route:          in.Route,
		Request:        req,
		Analysis:       analysis,
		StatementHash:  StatementHashWithDB(req.Database, analysis.NormalizedSQL, analysis.Mode, req.Params, req.Attached),
		Repeat:         in.Repeat,
		DeliveryMode:   deliveryMode,
		ExpiresAt:      in.ExpiresAt,
		Standing:       in.Standing,
		State:          StateReconciling,
		Registering:    true,
		Position:       NewPositionVector(),
		CatalogVersion: in.Route.CatalogVersion,
		LastBootID:     e.bootID,
		AnchorTime:     now,
		Armed:          true,
		Multiset:       RowMultiset{},
		Keyed:          KeyedMap{},
	}

	watermark, err := e.evaluator.OpenWatermark(ctx, in.Route, req, analysis)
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
	e.mu.Lock()
	e.indexLocked(sub)
	e.mu.Unlock()

	fires, evalRefusal, evalErr := e.runReconcilingEval(ctx, sub)
	if evalRefusal != nil || evalErr != nil {
		e.forget(sub)
		return RegisterResult{}, evalRefusal, evalErr
	}

	// The subscription is first stored with its first answer, so whatever ends the
	// registration before leaves nothing that a restart could bring back.
	if e.store != nil {
		if err := e.store.RegisterAtomic(ctx, sub, fires); err != nil {
			e.forget(sub)
			return RegisterResult{}, nil, err
		}
	}
	e.mu.Lock()
	sub.Registering = false
	if sub.State == StateTerminal {
		e.unscheduleLocked(sub.WatchID)
	}
	if !sub.ExpiresAt.IsZero() && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
	}
	if sub.DueAt != nil && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	}
	e.mu.Unlock()
	e.scheduled()

	e.deliverOrRetry(ctx, sub, fires...)

	return RegisterResult{
		WatchID:  sub.WatchID,
		Handle:   sub.Handle,
		State:    sub.State,
		Fires:    fires,
		Analysis: analysis,
		DueAt:    sub.DueAt,
	}, nil, nil
}

// startAt places a new subscription where its source stands.
func (s *Subscription) startAt(position PositionVector, mark OccurrenceWatermark) {
	s.Position = position
	if s.Analysis.Mode != sqlshape.ModeOccurrence {
		return
	}
	s.OccurrenceEpoch = mark.Epoch
	from := mark.LatestSeq
	switch s.Request.Since {
	case sqlshape.SinceRetained:
		from = 0
		if mark.OldestRetainedSeq > 0 {
			from = mark.OldestRetainedSeq - 1
		}
	case sqlshape.SinceOpen:
		for _, seq := range mark.OpenKeys {
			s.PendingOccRows = append(s.PendingOccRows, Row{OccurrenceEpoch: mark.Epoch, OccurrenceSeq: seq})
		}
	case sqlshape.SinceStart:
	}
	s.ExaminedThrough, s.DeliveredThrough = from, from
}

// indexLocked makes sub findable and, while it lives, gives it a turn.
func (e *Engine) indexLocked(sub *Subscription) {
	e.subsByID[sub.WatchID] = sub
	e.subsByHandle[sub.Handle] = sub
	if sub.InvocationID != "" {
		e.byInvocation[invocationKey(sub.Route.SessionID, sub.InvocationID)] = sub.WatchID
	}
	if sub.State != StateTerminal {
		e.order = append(e.order, sub.WatchID)
	}
}

// forget drops a subscription that has no row: a registration that did not
// commit, or one whose session was deleted.
func (e *Engine) forget(sub *Subscription) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.forgetLocked(sub)
}

func (e *Engine) forgetLocked(sub *Subscription) {
	sub.end(TerminalCanceled)
	sub.Undelivered = nil
	e.unscheduleLocked(sub.WatchID)
	e.deadlines.Remove(watch.KindSubscriptionDelivery, sub.WatchID)
	delete(e.subsByID, sub.WatchID)
	delete(e.subsByHandle, sub.Handle)
	if sub.InvocationID != "" {
		delete(e.byInvocation, invocationKey(sub.Route.SessionID, sub.InvocationID))
	}
	e.lookAgain(sub.Handle)
}

// lookAgain has the waits on handle ask whether anything is left to wait for.
func (e *Engine) lookAgain(handle string) {
	if e.arbiter != nil {
		e.arbiter.LookAgain(handle)
	}
}

// ForgetSession drops the subscriptions of a deleted session.
func (e *Engine) ForgetSession(sessionID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, sub := range e.subsByID {
		if sub.Route.SessionID == sessionID {
			e.forgetLocked(sub)
		}
	}
}

// unscheduleLocked takes away a subscription's turn and deadlines.
func (e *Engine) unscheduleLocked(watchID string) {
	e.deadlines.Remove(watch.KindWatchExpiry, watchID)
	e.deadlines.Remove(watch.KindSubscriptionDue, watchID)
	if i := slices.Index(e.order, watchID); i >= 0 {
		e.order = slices.Delete(e.order, i, i+1)
		if i < e.nextTurn {
			e.nextTurn--
		}
	}
}

func invocationKey(sessionID, invocationID string) string {
	return sessionID + "\x00" + invocationID
}

// Cancel persists terminal state atomically before mutating in-memory state
// so a restart can never reactivate a canceled watch.
func (e *Engine) Cancel(ctx context.Context, watchID string) error {
	e.mu.Lock()
	sub, ok := e.subsByID[watchID]
	if !ok || sub.State == StateTerminal {
		e.mu.Unlock()
		return nil
	}
	e.mu.Unlock()

	if e.store != nil {
		err := e.store.CancelAtomic(ctx, watchID, TerminalCanceled)
		if errors.Is(err, ErrSubscriptionGone) {
			e.forget(sub)
			return nil
		}
		if e.adoptStoredEnd(sub, err) {
			return nil
		}
		if err != nil {
			return err
		}
	}

	e.mu.Lock()
	e.terminateLocked(sub, TerminalCanceled)
	e.mu.Unlock()
	e.collectAgain(sub.Route.SessionID)
	return nil
}

// collectAgain gives the subscriptions of a session their turn after some of its
// unread fires may have gone. One that is still full finds that out itself.
func (e *Engine) collectAgain(sessionID string) {
	e.mu.Lock()
	any := false
	for _, sub := range e.subsByID {
		if sub.Full && sub.Route.SessionID == sessionID {
			sub.Full = false
			any = true
		}
	}
	e.mu.Unlock()
	if any {
		e.scheduled()
	}
}

// SignalHostAdvance signals one durable advance of a table in the host store.
func (e *Engine) SignalHostAdvance(row db.WakeWorkRow) {
	e.SignalAdvance(AdvanceEvent{
		Kind:     AdvanceData,
		Store:    StoreKey{Database: HostStoreDatabase, Store: row.Store, Table: row.Table},
		Revision: row.Revision,
	})
}

// SignalAdvance notifies matching live subscriptions of a data, visibility, or
// catalog advance. Pending evaluations coalesce to at most one per subscription.
func (e *Engine) SignalAdvance(ev AdvanceEvent) {
	if e.markAdvanced(ev) {
		e.scheduled()
	}
}

// markAdvanced reports whether any subscription reads what advanced.
func (e *Engine) markAdvanced(ev AdvanceEvent) bool {
	e.mu.Lock()
	defer e.mu.Unlock()

	matched := false
	for _, sub := range e.subsByID {
		if sub.State == StateTerminal || sub.Paused {
			continue
		}
		if !subscriptionMatchesAdvance(sub, ev) {
			continue
		}
		matched = true
		sub.PendingEval = true
		if ev.Kind == AdvanceVisibility {
			sub.PendingVisReason = ev.VisibilityReason
			sub.PendingNewRoute = ev.NewRoute
		}
		if ev.Kind == AdvanceCatalog && ev.CatalogVersion > sub.PendingCatalogVer {
			sub.PendingCatalogVer = ev.CatalogVersion
		}
	}
	return matched
}

func subscriptionMatchesAdvance(sub *Subscription, ev AdvanceEvent) bool {
	if sub.Analysis == nil {
		// Not readmitted yet; its evaluation is pending and reads everything.
		return true
	}
	if ev.Kind == AdvanceVisibility || ev.Kind == AdvanceCatalog {
		if ev.NewRoute != nil && ev.NewRoute.SessionID != "" && sub.Route.SessionID != "" && ev.NewRoute.SessionID != sub.Route.SessionID {
			return false
		}
		return true
	}
	if ev.Kind == AdvanceObserved {
		return (ev.SessionID == "" || ev.SessionID == sub.Route.SessionID) &&
			slices.ContainsFunc(sub.Analysis.RevisionInputs, func(input sqlshape.RevisionInput) bool {
				return input.Contract == sqlshape.ContractObserved && input.Store == ev.Store.Store
			})
	}
	for k := range sub.Position.Entries {
		if storeKeyMatchesAdvance(k, ev.Store) {
			return true
		}
	}
	for _, inp := range sub.Analysis.RevisionInputs {
		if storeKeyMatchesAdvance(StoreKey{Database: inp.Database, Store: inp.Store, Table: inp.Table}, ev.Store) {
			return true
		}
	}
	return false
}

func storeKeyMatchesAdvance(target, ev StoreKey) bool {
	if !strings.EqualFold(target.Store, ev.Store) || !strings.EqualFold(target.Table, ev.Table) {
		return false
	}
	return target.Database == ev.Database
}

// StepDueDeadlines pops due subscription deadlines and expirations from the
// shared DeadlineHeap and schedules them.
func (e *Engine) StepDueDeadlines(ctx context.Context) int {
	now := e.clock.Now()
	due := e.deadlines.PopDue(now)
	triggered := 0
	for _, entry := range due {
		switch entry.Key.Kind {
		case watch.KindWatchExpiry:
			e.mu.Lock()
			sub, ok := e.subsByID[entry.Key.ID]
			if ok && sub.State != StateTerminal {
				e.mu.Unlock()
				if !e.terminateWithNotice(ctx, sub, TerminalExpired) {
					e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, now.Add(retryDelays[len(retryDelays)-1]))
					continue
				}
				triggered++
				continue
			}
			e.mu.Unlock()
		case watch.KindSubscriptionDue:
			e.mu.Lock()
			if sub, ok := e.subsByID[entry.Key.ID]; ok && sub.State != StateTerminal {
				sub.PendingEval = true
				sub.PendingDueReached = true
				triggered++
			}
			e.mu.Unlock()
		case watch.KindSubscriptionDelivery:
			e.retryDeliveries(ctx, entry.Key.ID)
			triggered++
		}
	}
	return triggered
}

// StepScheduler runs one fair round over the pending subscriptions, one after
// the other.
func (e *Engine) StepScheduler(ctx context.Context) int {
	picked := e.takeTurns()
	for _, sub := range picked {
		e.takeTurn(ctx, sub)
	}
	return len(picked)
}

// StartEvaluations starts the evaluations whose turn it is and returns, so a
// slow statement holds up no other session. The end of one calls OnScheduled.
func (e *Engine) StartEvaluations(ctx context.Context, running *sync.WaitGroup) {
	for _, sub := range e.takeTurns() {
		running.Go(func() {
			e.takeTurn(ctx, sub)
			e.scheduled()
		})
	}
}

func (e *Engine) takeTurn(ctx context.Context, sub *Subscription) {
	defer func() {
		e.mu.Lock()
		sub.evaluating = false
		e.mu.Unlock()
	}()
	if e.admitRestored(ctx, sub.WatchID) {
		e.evaluateByID(ctx, sub.WatchID)
	}
}

// turns counts the evaluations that run: at most MaxConcurrentAgentPer in a
// project, and one in a session, whose evaluations share a limit of unread rows.
type turns struct {
	projects map[string]int
	sessions map[string]bool
}

func (e *Engine) turnsLocked() turns {
	t := turns{projects: map[string]int{}, sessions: map[string]bool{}}
	for _, sub := range e.subsByID {
		if sub.evaluating {
			t.add(sub)
		}
	}
	return t
}

func (t turns) add(sub *Subscription) {
	t.projects[sub.Route.ProjectID]++
	t.sessions[sub.Route.SessionID] = true
}

func (t turns) allow(sub *Subscription) bool {
	return sub.runnable() && !t.sessions[sub.Route.SessionID] && t.projects[sub.Route.ProjectID] < MaxConcurrentAgentPer
}

// takeTurns marks the subscriptions that may evaluate now, in turn.
func (e *Engine) takeTurns() []*Subscription {
	e.mu.Lock()
	defer e.mu.Unlock()
	now, running := e.clock.Now(), e.turnsLocked()
	var picked []*Subscription
	first, n := e.nextTurn, len(e.order)
	for i := range n {
		idx := (first + i) % n
		sub := e.subsByID[e.order[idx]]
		if sub == nil || sub.RetryAt.After(now) || !running.allow(sub) {
			continue
		}
		running.add(sub)
		sub.evaluating = true
		picked = append(picked, sub)
		e.nextTurn = (idx + 1) % n
	}
	return picked
}

// runnable reports work that waits only for its turn or its retry time.
func (s *Subscription) runnable() bool {
	return s.PendingEval && !s.Registering && s.State != StateTerminal && !s.Paused && !s.Full
}

// NextStep returns when the engine next has work, or false when only an advance,
// a registration or the end of an evaluation can bring it any.
func (e *Engine) NextStep() (time.Time, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var next time.Time
	found := false
	consider := func(at time.Time) {
		if !found || at.Before(next) {
			next, found = at, true
		}
	}
	if entry, ok := e.deadlines.Peek(); ok {
		consider(entry.DueAt)
	}
	running := e.turnsLocked()
	for _, sub := range e.subsByID {
		if running.allow(sub) {
			consider(sub.RetryAt)
		}
	}
	return next, found
}

func (e *Engine) scheduled() {
	if e.onScheduled != nil {
		e.onScheduled()
	}
}

// cloneForCandidate returns an isolated deep copy of sub's committed state so
// an evaluation can compute transitions and persist them before publishing to
// the live subscription.
func (s *Subscription) cloneForCandidate() *Subscription {
	cp := *s
	cp.Position = s.Position.Clone()
	if s.Multiset != nil {
		cp.Multiset = make(RowMultiset, len(s.Multiset))
		for k, v := range s.Multiset {
			cp.Multiset[k] = v
		}
	}
	if s.Keyed != nil {
		cp.Keyed = make(KeyedMap, len(s.Keyed))
		for k, v := range s.Keyed {
			cp.Keyed[k] = v
		}
	}
	if len(s.PendingOccRows) > 0 {
		cp.PendingOccRows = slices.Clone(s.PendingOccRows)
	}
	if s.DueAt != nil {
		d := *s.DueAt
		cp.DueAt = &d
	}
	return &cp
}

// end marks the subscription as ended and drops the working state that only its
// evaluations need.
func (s *Subscription) end(reason TerminalReason) {
	s.State, s.Terminal = StateTerminal, reason
	s.PendingEval = false
	s.Position = NewPositionVector()
	s.Multiset, s.Keyed, s.PendingOccRows = nil, nil, nil
}

// applyCandidateCommit publishes a durably-persisted candidate onto the live
// subscription while preserving any concurrent PendingEval / advance signals
// that arrived while the evaluation was in flight.
func (s *Subscription) applyCandidateCommit(cand *Subscription) {
	s.Route = cand.Route
	s.Analysis = cand.Analysis
	s.State = cand.State
	s.Terminal = cand.Terminal
	s.Position = cand.Position
	s.Complete = cand.Complete
	s.VisibilityGeneration = cand.VisibilityGeneration
	s.CatalogVersion = cand.CatalogVersion
	s.LastEvalID = cand.LastEvalID
	s.LastBootID = cand.LastBootID
	s.AnchorTime = cand.AnchorTime
	s.DueAt = cand.DueAt
	s.Armed = cand.Armed
	s.Multiset = cand.Multiset
	s.Keyed = cand.Keyed
	s.ResultDigest = cand.ResultDigest
	s.OccurrenceEpoch = cand.OccurrenceEpoch
	s.ExaminedThrough = cand.ExaminedThrough
	s.DeliveredThrough = cand.DeliveredThrough
	s.PendingOccRows = cand.PendingOccRows
	s.ConsecutiveSQLFailures = cand.ConsecutiveSQLFailures
	s.Contended = cand.Contended
	s.ContentionRetryIdx = cand.ContentionRetryIdx
	s.RetryAt = cand.RetryAt
	if cand.PendingEval && s.State != StateTerminal {
		s.PendingEval = true
	}
}

// Subscription returns a snapshot pointer of the subscription by ID.
func (e *Engine) Subscription(watchID string) (*Subscription, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sub, ok := e.subsByID[watchID]
	return sub, ok
}

// SubscriptionByHandle returns the subscription registered under handle.
func (e *Engine) SubscriptionByHandle(handle string) (*Subscription, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sub, ok := e.subsByHandle[handle]
	return sub, ok
}

// AuthorizeHandle verifies that handle exists, belongs to caller's positive
// SessionID and OwnerID, has a non-empty VisibilityFingerprint, and still
// passes current Authorize + sqlshape.Analyze checks.
func (e *Engine) AuthorizeHandle(ctx context.Context, caller RouteContext, handle string) (*Subscription, error) {
	if caller.SessionID == "" || caller.OwnerID == "" || caller.VisibilityFingerprint == "" {
		return nil, ErrAuthorityUnavailable
	}
	e.mu.Lock()
	sub, ok := e.subsByHandle[handle]
	if !ok || sub == nil {
		e.mu.Unlock()
		return nil, ErrAuthorityUnavailable
	}
	if sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.mu.Unlock()
		return nil, ErrAuthorityUnavailable
	}
	req := sub.Request
	e.mu.Unlock()

	liveRoute, lErr := e.resolveLiveRoute(ctx, sub)
	if lErr != nil {
		return nil, lErr
	}
	if liveRoute.SessionID != caller.SessionID || liveRoute.OwnerID != caller.OwnerID ||
		liveRoute.VisibilityFingerprint == "" || liveRoute.VisibilityFingerprint != caller.VisibilityFingerprint {
		return nil, fmt.Errorf("%w: the caller reads under another visibility", ErrAuthorityRevoked)
	}

	if _, err := e.readmit(ctx, liveRoute, req); err != nil {
		return nil, err
	}
	return sub, nil
}

// EndUnreadable settles a subscription of caller whose query it may no longer
// read: a live one ends, one that had ended loses what it still owes, and either
// owes a notice of that, which holds no data. It returns false when the query is
// readable.
func (e *Engine) EndUnreadable(ctx context.Context, caller RouteContext, handle string) (bool, error) {
	e.mu.Lock()
	sub := e.subsByHandle[handle]
	if sub == nil || caller.SessionID == "" || sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.mu.Unlock()
		return false, ErrAuthorityUnavailable
	}
	e.mu.Unlock()
	route, err := e.resolveLiveRoute(ctx, sub)
	if err == nil {
		_, err = e.readmit(ctx, route, sub.Request)
	}
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, ErrAuthorityRevoked) {
		return false, err
	}
	reason := revocationReason(err)
	notice, err := e.endWithNotice(ctx, sub, reason)
	if err != nil {
		return false, err
	}
	if notice == nil && e.store != nil {
		e.mu.Lock()
		owed := e.buildOwedTerminalNotice(sub, reason)
		e.mu.Unlock()
		replaced, err := e.store.ReplaceUnreadable(ctx, owed)
		if err != nil {
			return false, err
		}
		if replaced {
			e.forgetWithdrawn(ctx, sub)
			notice = &owed
		}
	}
	if notice != nil {
		e.deliverOrRetry(ctx, sub, *notice)
	}
	return true, nil
}

// CancelForRoute cancels a subscription by handle ONLY if caller owns it.
func (e *Engine) CancelForRoute(ctx context.Context, caller RouteContext, handle string) error {
	if caller.SessionID == "" || caller.OwnerID == "" {
		return ErrAuthorityUnavailable
	}
	e.mu.Lock()
	sub, ok := e.subsByHandle[handle]
	if !ok || sub == nil || sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.mu.Unlock()
		return ErrAuthorityUnavailable
	}
	watchID := sub.WatchID
	e.mu.Unlock()
	return e.Cancel(ctx, watchID)
}

// PauseForRoute stops the evaluations of a live subscription owned by caller. It
// keeps its place, so nothing that changes meanwhile is lost.
func (e *Engine) PauseForRoute(ctx context.Context, caller RouteContext, handle string) error {
	if caller.SessionID == "" || caller.OwnerID == "" {
		return ErrAuthorityUnavailable
	}
	e.mu.Lock()
	sub, ok := e.subsByHandle[handle]
	owned := ok && sub.State != StateTerminal && sub.Route.SessionID == caller.SessionID && sub.Route.OwnerID == caller.OwnerID
	e.mu.Unlock()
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
	e.mu.Lock()
	ended := sub.State == StateTerminal
	e.mu.Unlock()
	if ended {
		return ErrSubscriptionTerminal
	}
	if err := e.setPaused(ctx, sub, false); err != nil {
		return err
	}
	e.scheduled()
	return nil
}

func (e *Engine) setPaused(ctx context.Context, sub *Subscription, paused bool) error {
	if e.store != nil {
		if err := e.store.SetPaused(ctx, sub.WatchID, paused); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	sub.Paused = paused
	if !paused {
		sub.PendingEval = true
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
	e.mu.Lock()
	sub, ok := e.subsByHandle[handle]
	if !ok || sub == nil || sub.State == StateTerminal || sub.Route.SessionID != caller.SessionID || sub.Route.OwnerID != caller.OwnerID {
		e.mu.Unlock()
		return ErrAuthorityUnavailable
	}
	e.mu.Unlock()

	if e.store != nil {
		if err := e.store.SetDeliveryMode(ctx, sub.WatchID, deliveryMode); err != nil {
			return err
		}
	}
	e.mu.Lock()
	sub.DeliveryMode = deliveryMode
	e.mu.Unlock()
	if deliveryMode == DeliverWake && e.onDeliverWake != nil {
		e.onDeliverWake(caller.SessionID)
	}
	return nil
}

// LiveHandles lists the live subscriptions of a session in the order they began.
func (e *Engine) LiveHandles(sessionID string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var handles []string
	for _, id := range e.order {
		if sub := e.subsByID[id]; sub != nil && sub.Route.SessionID == sessionID {
			handles = append(handles, sub.Handle)
		}
	}
	return handles
}

func opaquePositionToken(pos PositionVector, evalID int64) string {
	h := sha256.New()
	fmt.Fprintf(h, "eval:%d;", evalID)
	keys := make([]StoreKey, 0, len(pos.Entries))
	for k := range pos.Entries {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b StoreKey) int {
		return cmp.Or(strings.Compare(a.Database, b.Database), strings.Compare(a.Store, b.Store), strings.Compare(a.Table, b.Table))
	})
	for _, k := range keys {
		fmt.Fprintf(h, "%q.%q.%q=%d;", k.Database, k.Store, k.Table, pos.Entries[k])
	}
	return "pos_" + hex.EncodeToString(h.Sum(nil))[:16]
}
