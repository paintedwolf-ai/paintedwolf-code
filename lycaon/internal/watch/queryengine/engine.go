package queryengine

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// RegisterInput carries the parameters to register a query subscription.
type RegisterInput struct {
	WatchID      string
	Handle       string
	InvocationID string
	Class        ScheduleClass
	Route        RouteContext
	Request      sqlshape.AnalyzeRequest
	Repeat       bool
	ExpiresAt    time.Time
	Standing     bool
}

// RegisterResult is returned after registration and initial reconciliation commit.
type RegisterResult struct {
	WatchID    string
	Handle     string
	State      SubscriptionState
	Fire       *DeliveryEnvelope
	Replayed   bool
	Analysis   *sqlshape.Analysis
	DueAt      *time.Time
}

// PreviewResult is the structured output of --preview (SD21 §5b).
type PreviewResult struct {
	Admitted          bool                       `json:"admitted"`
	Refusal           *sqlshape.Refusal          `json:"refusal,omitempty"`
	ReadRelations     []string                   `json:"read_relations,omitempty"`
	PositionStores    []StoreKey                 `json:"position_stores,omitempty"`
	EffectiveRoute    string                     `json:"effective_route,omitempty"`
	Mode              sqlshape.Mode              `json:"mode,omitempty"`
	HoldsNow          *bool                      `json:"holds_now,omitempty"`
	RowCount          int                        `json:"row_count,omitempty"`
	KeyCount          int                        `json:"key_count,omitempty"`
	BacklogSize       int64                      `json:"backlog_size,omitempty"`
	DueAt             *time.Time                 `json:"due_at,omitempty"`
	Complete          bool                       `json:"complete"`
	IncompleteReason  string                     `json:"incomplete_reason,omitempty"`
	FixedKinds        map[string][]string        `json:"fixed_kinds,omitempty"`
	KnownKeys         map[string]bool            `json:"known_keys,omitempty"`
	SinceOptions      []sqlshape.Since           `json:"since_options,omitempty"`
	WorkspaceID       string                     `json:"workspace_id,omitempty"`
	BaselineID        string                     `json:"baseline_id,omitempty"`
	IncludedResults   []string                   `json:"included_results,omitempty"`
	Inputs            []sqlshape.RevisionInput   `json:"inputs,omitempty"`
	TransientCoalesce bool                       `json:"transient_coalesce,omitempty"`
	KeyStability      sqlshape.KeyStability      `json:"key_stability,omitempty"`
	DuplicateOf       string                     `json:"duplicate_of,omitempty"`
}

// RetrievalEntry stores omitted rows for a delivery's lifetime.
type RetrievalEntry struct {
	Handle                string
	WatchID               string
	ProjectID             string
	SessionID             string
	OwnerID               string
	Role                  string
	VisibilityFingerprint string
	Persistable           bool
	BootID                string
	Rows                  []Row
	PinnedCount           int
	ExpiresAt             time.Time
	Consumed              bool
}

// ErrEvidenceExpired is returned when reading a retrieval handle whose lifetime ended.
var ErrEvidenceExpired = errors.New("evidence_expired")

// Subscription holds the durable and runtime state of one query subscription.
type Subscription struct {
	WatchID       string
	Handle        string
	InvocationID  string
	Class         ScheduleClass
	Route         RouteContext
	Request       sqlshape.AnalyzeRequest
	Analysis      *sqlshape.Analysis
	StatementHash string
	Repeat        bool
	ExpiresAt     time.Time
	Standing      bool
	State         SubscriptionState
	Terminal      TerminalReason

	// Committed evaluation state (SD21 §8).
	Position             PositionVector
	Complete             bool
	VisibilityGeneration int64
	CatalogVersion       int64
	LastEvalID           int64
	LastBootID           string
	AnchorTime           time.Time // registration or last elapsed fire instant
	LastFiredMono        *time.Duration
	DueAt                *time.Time

	// Mode-specific committed state (SD21 §5).
	Armed            bool
	Multiset         RowMultiset
	Keyed            KeyedMap
	ResultDigest     [32]byte
	OccurrenceEpoch  string
	ExaminedThrough  int64
	DeliveredThrough int64
	PendingOccRows   []Row // examined, undelivered eligible occurrences

	// Contention & error tracking (SD21 §8, §9).
	ConsecutiveSQLFailures int
	Contended              bool
	ContentionRetryIdx     int
	RetryAfterStep         int64

	// Pending evaluation & causal ancestry (SD21 §12).
	PendingEval        bool
	PendingVisReason   VisibilityReason
	PendingNewRoute    *RouteContext
	PendingCatalogVer  int64
	PendingDueReached  bool
	PendingAdvancesAllCausal bool
	PendingCausalIDs   map[string]bool
	HasExternalAdvance bool

	// Delivery parking & retention counts (SD21 §13).
	DeliveryParked          bool
	ParkedEnvelopes         []DeliveryEnvelope
	PinnedCount             int
	Counts                  RetentionCounts
	EvaluationCount         int64
	PresentationReservedID  string
	PresentationCommittedID string
}

// Engine is the one shared query subscription engine for host plans, agent
// wait/subscribe builtins, and standing watches.
type Engine struct {
	mu           sync.Mutex
	bootID       string
	clock        watch.Clock
	deadlines    *watch.DeadlineHeap
	catalog      sqlshape.CatalogView
	evaluator    SourceEvaluator
	keyProvider  HostKeyProvider
	store        DurableStore
	onDelivery   func(DeliveryEnvelope) error

	subsByID     map[string]*Subscription
	subsByHandle map[string]*Subscription
	byInvocation map[string]string // session+invocation -> watchID
	orderHost    []string
	orderAgent   []string
	rrHost       int
	rrAgent      int
	stepCount    int64
	evalSeq      int64

	// Per-project pin accounting and delivery parking queue (SD21 §13).
	projectPins   map[string]int
	parkedQueue   map[string][]string // projectID -> watchIDs in FIFO order
	retrievals    map[string]*RetrievalEntry
	handleSeq     int64
	pinQuota      int
}

// Config configures a new Engine.
type Config struct {
	BootID      string
	Clock       watch.Clock
	Deadlines   *watch.DeadlineHeap
	Catalog     sqlshape.CatalogView
	Evaluator   SourceEvaluator
	KeyProvider HostKeyProvider
	Store       DurableStore
	OnDelivery  func(DeliveryEnvelope) error
	PinQuota    int // defaults to PerProjectPinQuota (50,000)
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
	quota := cfg.PinQuota
	if quota <= 0 {
		quota = PerProjectPinQuota
	}
	return &Engine{
		bootID:       boot,
		clock:        clk,
		deadlines:    heap,
		catalog:      cfg.Catalog,
		evaluator:    cfg.Evaluator,
		keyProvider:  cfg.KeyProvider,
		store:        cfg.Store,
		onDelivery:   cfg.OnDelivery,
		subsByID:     map[string]*Subscription{},
		subsByHandle: map[string]*Subscription{},
		byInvocation: map[string]string{},
		projectPins:  map[string]int{},
		parkedQueue:  map[string][]string{},
		retrievals:   map[string]*RetrievalEntry{},
		pinQuota:     quota,
	}
}

// Preview runs admission and one evaluation without registering state, taking
// pins, or earning credit (SD21 §5b).
func (e *Engine) Preview(ctx context.Context, route RouteContext, req sqlshape.AnalyzeRequest) (PreviewResult, error) {
	if e.evaluator == nil {
		return PreviewResult{}, errors.New("source evaluator is nil")
	}
	auth, err := e.evaluator.Authorize(ctx, route, req)
	if err != nil {
		return PreviewResult{}, err
	}
	analysis, refusal := sqlshape.Analyze(req, e.catalog, auth)
	if refusal != nil {
		return PreviewResult{
			Admitted: false,
			Refusal:  refusal,
		}, nil
	}

	stmtHash := StatementHash(analysis.NormalizedSQL, analysis.Mode, req.Params, req.Attached)
	tempSub := &Subscription{
		WatchID:       "preview",
		Handle:        "preview",
		Class:         ClassAgent,
		Route:         route,
		Request:       req,
		Analysis:      analysis,
		StatementHash: stmtHash,
		AnchorTime:    e.clock.Now(),
	}
	snap, evalErr := e.evaluator.Evaluate(ctx, route, tempSub)
	if evalErr != nil {
		var ee *EvalError
		if errors.As(evalErr, &ee) && ee.Code == EvalErrBudget {
			return PreviewResult{
				Admitted: false,
				Refusal: &sqlshape.Refusal{
					Code:   "WATCH_QUERY_UNWATCHABLE",
					Reason: sqlshape.RefusalBudget,
				},
			}, nil
		}
		return PreviewResult{
			Admitted: false,
			Refusal: &sqlshape.Refusal{
				Code:   "WATCH_QUERY_UNWATCHABLE",
				Reason: sqlshape.RefusalInvalidSQL,
			},
		}, nil
	}

	stores := make([]StoreKey, 0, len(analysis.RevisionInputs))
	for _, inp := range analysis.RevisionInputs {
		stores = append(stores, StoreKey{Store: inp.Store, Table: inp.Table})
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
		WorkspaceID:      route.WorkspaceID,
		BaselineID:       route.BaselineID,
		IncludedResults:  route.IncludedResults,
		Inputs:           analysis.RevisionInputs,
		KeyStability:     analysis.KeyStability,
	}
	if analysis.Mode == sqlshape.ModeSatisfied {
		holds := len(snap.Rows) > 0
		if len(snap.Branches) > 0 {
			holds = false
			for _, br := range snap.Branches {
				if br.Complete && len(br.Rows) > 0 {
					holds = true
					break
				}
			}
		}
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
	if known, kErr := e.evaluator.CheckKnownKeys(ctx, route, analysis); kErr == nil && len(known) > 0 {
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

// Register admits, takes the atomic watermark + retention pin (plus observed
// handshake), runs the initial reconciling evaluation, and commits armed or
// waiting_for_completeness (SD21 §7).
func (e *Engine) Register(ctx context.Context, in RegisterInput) (RegisterResult, *sqlshape.Refusal, error) {
	if e.evaluator == nil {
		return RegisterResult{}, nil, errors.New("source evaluator is nil")
	}
	if in.Class == "" {
		in.Class = ClassAgent
	}

	// Idempotent retry on same invocation identity.
	invKey := in.Route.SessionID + "\x00" + in.InvocationID
	if in.InvocationID != "" {
		e.mu.Lock()
		if existingID, ok := e.byInvocation[invKey]; ok {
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
		return RegisterResult{}, nil, err
	}
	analysis, refusal := sqlshape.Analyze(req, e.catalog, auth)
	if refusal != nil {
		return RegisterResult{}, refusal, nil
	}

	// Step 1: observed handshake registers interest BEFORE recording watermark.
	var observedWM map[StoreKey]int64
	if analysis.HasObservedInput {
		observedWM, err = e.evaluator.RegisterObservedInterest(ctx, in.WatchID, analysis.RevisionInputs)
		if err != nil {
			return RegisterResult{}, nil, err
		}
	}

	now := e.clock.Now()
	sub := &Subscription{
		WatchID:        in.WatchID,
		Handle:         in.Handle,
		InvocationID:   in.InvocationID,
		Class:          in.Class,
		Route:          in.Route,
		Request:        req,
		Analysis:       analysis,
		StatementHash:  StatementHash(analysis.NormalizedSQL, analysis.Mode, req.Params, req.Attached),
		Repeat:         in.Repeat,
		ExpiresAt:      in.ExpiresAt,
		Standing:       in.Standing,
		State:          StateReconciling,
		Position:       NewPositionVector(),
		CatalogVersion: in.Route.CatalogVersion,
		LastBootID:     e.bootID,
		AnchorTime:     now,
		Armed:          true,
		Multiset:       RowMultiset{},
		Keyed:          KeyedMap{},
	}

	applyWatermark := func(tx *sql.Tx) error {
		wmPos, occWM, wErr := e.evaluator.ReadWatermark(ctx, tx, in.Route, analysis)
		if wErr != nil {
			return wErr
		}
		for k, rev := range observedWM {
			if rev > wmPos.Entries[k] {
				wmPos.Entries[k] = rev
			}
		}
		sub.Position = wmPos
		if analysis.Mode == sqlshape.ModeOccurrence {
			sub.OccurrenceEpoch = occWM.Epoch
			switch req.Since {
			case sqlshape.SinceRetained:
				if occWM.OldestRetainedSeq > 0 {
					sub.ExaminedThrough = occWM.OldestRetainedSeq - 1
					sub.DeliveredThrough = occWM.OldestRetainedSeq - 1
				}
			case sqlshape.SinceOpen:
				sub.ExaminedThrough = occWM.LatestSeq
				sub.DeliveredThrough = occWM.LatestSeq
				for _, seq := range occWM.OpenKeys {
					sub.PendingOccRows = append(sub.PendingOccRows, Row{
						OccurrenceEpoch: occWM.Epoch,
						OccurrenceSeq:   seq,
					})
				}
			default: // SinceStart
				sub.ExaminedThrough = occWM.LatestSeq
				sub.DeliveredThrough = occWM.LatestSeq
			}
		}
		return nil
	}

	// Step 1b: ONE atomic store transaction reads watermark, acquires pin, and
	// persists registration in StateReconciling BEFORE reconciliation so
	// retention cannot interleave and advances during reconciliation are preserved.
	if e.store != nil {
		if err := e.store.RegisterAtomic(ctx, sub, applyWatermark); err != nil {
			if analysis.HasObservedInput {
				_ = e.evaluator.ReleaseObservedInterest(ctx, in.WatchID)
			}
			return RegisterResult{}, nil, err
		}
	} else {
		if err := applyWatermark(nil); err != nil {
			if analysis.HasObservedInput {
				_ = e.evaluator.ReleaseObservedInterest(ctx, in.WatchID)
			}
			return RegisterResult{}, nil, err
		}
	}

	e.mu.Lock()
	e.subsByID[sub.WatchID] = sub
	e.subsByHandle[sub.Handle] = sub
	if in.InvocationID != "" {
		e.byInvocation[invKey] = sub.WatchID
	}
	if sub.Class == ClassHost {
		e.orderHost = append(e.orderHost, sub.WatchID)
	} else {
		e.orderAgent = append(e.orderAgent, sub.WatchID)
	}
	e.mu.Unlock()

	// Step 2: initial reconciling evaluation (every candidate validates before publication).
	fire, retEntry, evalRefusal, evalErr := e.runReconcilingEval(ctx, sub)
	if evalRefusal != nil || evalErr != nil {
		// Transactionally remove registration, release pins, and release observed interest.
		e.mu.Lock()
		delete(e.subsByID, sub.WatchID)
		delete(e.subsByHandle, sub.Handle)
		if in.InvocationID != "" {
			delete(e.byInvocation, invKey)
		}
		e.releaseSubscriptionPinsLocked(sub)
		e.mu.Unlock()
		if e.store != nil {
			_ = e.store.DeleteSubscription(ctx, sub.WatchID)
		}
		if analysis.HasObservedInput {
			_ = e.evaluator.ReleaseObservedInterest(ctx, in.WatchID)
		}
		return RegisterResult{}, evalRefusal, evalErr
	}

	// Commit evaluation cursor, pins, retrieval, and presentation reservation atomically.
	if e.store != nil {
		if err := e.store.CommitEvaluationAtomic(ctx, sub, retEntry); err != nil {
			// Do not expose success ahead of durable persistence; roll back registration.
			e.mu.Lock()
			delete(e.subsByID, sub.WatchID)
			delete(e.subsByHandle, sub.Handle)
			if in.InvocationID != "" {
				delete(e.byInvocation, invKey)
			}
			e.releaseSubscriptionPinsLocked(sub)
			e.mu.Unlock()
			_ = e.store.DeleteSubscription(ctx, sub.WatchID)
			if analysis.HasObservedInput {
				_ = e.evaluator.ReleaseObservedInterest(ctx, in.WatchID)
			}
			return RegisterResult{}, nil, err
		}
	}
	e.mu.Lock()
	if retEntry != nil {
		e.retrievals[retEntry.Handle] = retEntry
	}
	if !sub.ExpiresAt.IsZero() && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
	}
	if sub.DueAt != nil && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	}
	e.mu.Unlock()

	if fire != nil {
		if err := e.emitOrPark(ctx, sub, *fire); err != nil {
			return RegisterResult{}, nil, err
		}
	}

	return RegisterResult{
		WatchID:  sub.WatchID,
		Handle:   sub.Handle,
		State:    sub.State,
		Fire:     fire,
		Analysis: analysis,
		DueAt:    sub.DueAt,
	}, nil, nil
}

// Cancel persists terminal state atomically BEFORE mutating in-memory state
// so a restart can never reactivate a canceled watch, and releases all pins
// and observed interests.
func (e *Engine) Cancel(ctx context.Context, watchID string) error {
	e.mu.Lock()
	sub, ok := e.subsByID[watchID]
	if !ok || sub.State == StateTerminal {
		e.mu.Unlock()
		return nil
	}
	hasObs := sub.Analysis != nil && sub.Analysis.HasObservedInput
	projectID := sub.Route.ProjectID
	e.mu.Unlock()

	if e.store != nil {
		if err := e.store.CancelAtomic(ctx, watchID, TerminalCanceled); err != nil {
			return err
		}
	}

	e.mu.Lock()
	sub.State = StateTerminal
	sub.Terminal = TerminalCanceled
	sub.PendingEval = false
	released := e.releaseSubscriptionPinsLocked(sub)
	e.deadlines.Remove(watch.KindWatchExpiry, sub.WatchID)
	e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
	e.mu.Unlock()

	if hasObs && e.evaluator != nil {
		_ = e.evaluator.ReleaseObservedInterest(ctx, watchID)
	}
	if released > 0 {
		e.drainParkedDeliveries(ctx, projectID)
	}
	return nil
}

// SignalAdvance notifies matching live subscriptions of a data, visibility, or
// catalog advance. Pending evaluations coalesce to at most one per subscription.
func (e *Engine) SignalAdvance(ev AdvanceEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, sub := range e.subsByID {
		if sub.State == StateTerminal || sub.State == StatePaused {
			continue
		}
		if !subscriptionMatchesAdvance(sub, ev) {
			continue
		}
		sub.PendingEval = true
		if ev.Kind == AdvanceVisibility {
			sub.PendingVisReason = ev.VisibilityReason
			sub.PendingNewRoute = ev.NewRoute
		}
		if ev.Kind == AdvanceCatalog && ev.CatalogVersion > sub.PendingCatalogVer {
			sub.PendingCatalogVer = ev.CatalogVersion
		}
		// Causal ancestry tracking for cycle detection of any length (SD21 §12).
		if len(ev.CausalWatchIDs) == 0 {
			sub.HasExternalAdvance = true
		} else {
			if sub.PendingCausalIDs == nil {
				sub.PendingCausalIDs = map[string]bool{}
			}
			carriesSelf := false
			for _, id := range ev.CausalWatchIDs {
				sub.PendingCausalIDs[id] = true
				if id == sub.WatchID {
					carriesSelf = true
				}
			}
			if !carriesSelf {
				sub.HasExternalAdvance = true
			}
		}
	}
}

func subscriptionMatchesAdvance(sub *Subscription, ev AdvanceEvent) bool {
	if ev.Kind == AdvanceVisibility || ev.Kind == AdvanceCatalog {
		if ev.NewRoute != nil && ev.NewRoute.SessionID != "" && sub.Route.SessionID != "" && ev.NewRoute.SessionID != sub.Route.SessionID {
			return false
		}
		return true
	}
	for k := range sub.Position.Entries {
		if strings.EqualFold(k.Store, ev.Store.Store) && strings.EqualFold(k.Table, ev.Store.Table) {
			return true
		}
	}
	for _, inp := range sub.Analysis.RevisionInputs {
		if strings.EqualFold(inp.Store, ev.Store.Store) && strings.EqualFold(inp.Table, ev.Store.Table) {
			return true
		}
	}
	return false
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
				projectID := sub.Route.ProjectID
				hasObs := sub.Analysis != nil && sub.Analysis.HasObservedInput
				e.mu.Unlock()
				if e.store != nil {
					if err := e.store.CancelAtomic(ctx, sub.WatchID, TerminalExpired); err != nil {
						continue
					}
				}
				e.mu.Lock()
				sub.State = StateTerminal
				sub.Terminal = TerminalExpired
				sub.PendingEval = false
				released := e.releaseSubscriptionPinsLocked(sub)
				e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
				e.mu.Unlock()
				if hasObs && e.evaluator != nil {
					_ = e.evaluator.ReleaseObservedInterest(ctx, sub.WatchID)
				}
				if released > 0 {
					e.drainParkedDeliveries(ctx, projectID)
				}
				triggered++
				continue
			}
			e.mu.Unlock()
		case watch.KindSubscriptionDue:
			e.mu.Lock()
			if sub, ok := e.subsByID[entry.Key.ID]; ok && sub.State != StateTerminal && sub.State != StatePaused {
				sub.PendingEval = true
				sub.PendingDueReached = true
				sub.HasExternalAdvance = true
				triggered++
			}
			e.mu.Unlock()
		}
	}
	return triggered
}

// StepScheduler runs one scheduler round: host class first (independent slot,
// never blocked by agent work), then agent class (fair round-robin, bounded to
// at most MaxConcurrentAgentPer per project).
func (e *Engine) StepScheduler(ctx context.Context) int {
	e.mu.Lock()
	e.stepCount++
	curStep := e.stepCount
	hostID := e.pickNextPendingLocked(&e.orderHost, &e.rrHost, curStep)
	agentIDs := e.pickPendingAgentsLocked(curStep)
	e.mu.Unlock()

	ran := 0
	if hostID != "" {
		e.evaluateByID(ctx, hostID, curStep)
		ran++
	}
	for _, id := range agentIDs {
		e.evaluateByID(ctx, id, curStep)
		ran++
	}
	return ran
}

func (e *Engine) pickNextPendingLocked(order *[]string, rr *int, curStep int64) string {
	n := len(*order)
	if n == 0 {
		return ""
	}
	for i := 0; i < n; i++ {
		idx := (*rr + i) % n
		id := (*order)[idx]
		sub := e.subsByID[id]
		if sub == nil || sub.State == StateTerminal || sub.State == StatePaused {
			continue
		}
		if !sub.PendingEval {
			continue
		}
		if sub.RetryAfterStep > curStep {
			continue
		}
		*rr = (idx + 1) % n
		return id
	}
	return ""
}

func (e *Engine) pickPendingAgentsLocked(curStep int64) []string {
	n := len(e.orderAgent)
	if n == 0 {
		return nil
	}
	perProject := map[string]int{}
	var picked []string
	for i := 0; i < n; i++ {
		idx := (e.rrAgent + i) % n
		id := e.orderAgent[idx]
		sub := e.subsByID[id]
		if sub == nil || sub.State == StateTerminal || sub.State == StatePaused || !sub.PendingEval {
			continue
		}
		if sub.RetryAfterStep > curStep {
			continue
		}
		if perProject[sub.Route.ProjectID] >= MaxConcurrentAgentPer {
			continue
		}
		perProject[sub.Route.ProjectID]++
		picked = append(picked, id)
		e.rrAgent = (idx + 1) % n
	}
	return picked
}

// RestoreFromStore restores active subscriptions, durable retrievals, pin
// counts, and uncommitted presentation reservations into a fresh Engine.
// It FAILS CLOSED when evaluator or catalog bindings are missing, when durable
// state is malformed, or when re-authorization fails — revoked or invalid
// subscriptions are terminated in the store and never inserted or presented.
func (e *Engine) RestoreFromStore(ctx context.Context) (int, error) {
	if e.store == nil {
		return 0, nil
	}
	if e.evaluator == nil || e.catalog == nil {
		return 0, ErrAuthorityUnavailable
	}
	subs, retrievals, err := e.store.LoadActive(ctx)
	if err != nil {
		return 0, err
	}

	var uncommitted []struct {
		sub *Subscription
		env DeliveryEnvelope
	}
	authorizedIDs := map[string]bool{}
	restoredCount := 0

	for _, sub := range subs {
		// Fail closed: every restored subscription MUST re-authorize under current bindings.
		auth, aErr := e.evaluator.Authorize(ctx, sub.Route, sub.Request)
		if aErr != nil || !auth.Compiled || len(auth.Withheld) > 0 || len(auth.Removed) > 0 {
			term := TerminalAuthorityLost
			if len(auth.Removed) > 0 {
				term = TerminalRelationRemoved
			}
			if cErr := e.store.CancelAtomic(ctx, sub.WatchID, term); cErr != nil {
				return restoredCount, cErr
			}
			continue
		}
		ana, ref := sqlshape.Analyze(sub.Request, e.catalog, auth)
		if ref != nil {
			term := TerminalAuthorityLost
			if ref.Reason == sqlshape.RefusalRelationRemoved {
				term = TerminalRelationRemoved
			}
			if cErr := e.store.CancelAtomic(ctx, sub.WatchID, term); cErr != nil {
				return restoredCount, cErr
			}
			continue
		}
		sub.Analysis = ana
		sub.StatementHash = StatementHash(ana.NormalizedSQL, ana.Mode, sub.Request.Params, sub.Request.Attached)
		authorizedIDs[sub.WatchID] = true
		restoredCount++

		e.mu.Lock()
		e.subsByID[sub.WatchID] = sub
		e.subsByHandle[sub.Handle] = sub
		if sub.InvocationID != "" {
			e.byInvocation[sub.Route.SessionID+"\x00"+sub.InvocationID] = sub.WatchID
		}
		if sub.Class == ClassHost {
			e.orderHost = append(e.orderHost, sub.WatchID)
		} else {
			e.orderAgent = append(e.orderAgent, sub.WatchID)
		}
		if sub.PinnedCount > 0 {
			e.projectPins[sub.Route.ProjectID] += sub.PinnedCount
		}
		if !sub.ExpiresAt.IsZero() && sub.State != StateTerminal {
			e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
		}
		if sub.PresentationReservedID != "" && sub.PresentationReservedID != sub.PresentationCommittedID {
			pres := PresentationReference
			if sub.Class == ClassHost {
				pres = PresentationPrimary
			}
			uncommitted = append(uncommitted, struct {
				sub *Subscription
				env DeliveryEnvelope
			}{
				sub: sub,
				env: DeliveryEnvelope{
					Handle:            sub.Handle,
					WatchID:           sub.WatchID,
					StatementHash:     sub.StatementHash,
					Mode:              ana.Mode,
					Reason:            DeliverySatisfied,
					PositionToken:     opaquePositionToken(sub.Position, sub.LastEvalID),
					Complete:          sub.Complete,
					PresentationClass: pres,
					PresentationID:    sub.PresentationReservedID,
					DeliveredAt:       e.clock.Now(),
				},
			})
		}
		if sub.State != StateTerminal && sub.State != StatePaused {
			sub.PendingEval = true
			sub.HasExternalAdvance = true
		}
		e.mu.Unlock()
	}

	e.mu.Lock()
	for _, ret := range retrievals {
		// Only attach retrievals whose owning subscription was restored and authorized.
		if authorizedIDs[ret.WatchID] {
			e.retrievals[ret.Handle] = ret
		}
	}
	e.mu.Unlock()

	// Drain durable wake work written before crash/restart (lost-hint recovery).
	wakeRows, wErr := e.store.DrainWakeWork(ctx, 512)
	if wErr != nil {
		return restoredCount, wErr
	}
	for _, wr := range wakeRows {
		e.SignalAdvance(AdvanceEvent{
			Kind:           AdvanceKind(wr.AdvanceKind),
			Store:          StoreKey{Store: wr.Store, Table: wr.Table},
			Revision:       wr.Revision,
			CausalWatchIDs: wr.CausalWatchIDs,
		})
	}

	for _, u := range uncommitted {
		if err := e.emitOrPark(ctx, u.sub, u.env); err != nil {
			e.mu.Lock()
			u.sub.PendingEval = true
			e.mu.Unlock()
		}
	}
	return restoredCount, nil
}

// cloneForCandidate returns an isolated deep copy of sub's committed state so
// an evaluation can compute transitions and persist them BEFORE publishing to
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
	s.RetryAfterStep = cand.RetryAfterStep
	s.Counts = cand.Counts
	s.PresentationReservedID = cand.PresentationReservedID
	if cand.PendingEval && s.State != StateTerminal {
		s.PendingEval = true
	}
}

// RecoverOnBoot assigns a new boot identity and schedules every live
// subscription to evaluate once against its committed state without replaying
// occurrences or dropping pins.
func (e *Engine) RecoverOnBoot(newBootID string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	if newBootID == "" {
		newBootID = fmt.Sprintf("boot-%d", e.clock.Now().UnixNano())
	}
	e.bootID = newBootID
	count := 0
	for _, sub := range e.subsByID {
		if sub.State == StateTerminal || sub.State == StatePaused {
			continue
		}
		sub.PendingEval = true
		sub.HasExternalAdvance = true
		count++
	}
	return count
}

// Subscription returns a snapshot pointer of the subscription by ID.
func (e *Engine) Subscription(watchID string) (*Subscription, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	sub, ok := e.subsByID[watchID]
	return sub, ok
}

// ProjectPinCount returns the current number of pinned occurrences for projectID.
func (e *Engine) ProjectPinCount(projectID string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.projectPins[projectID]
}

func opaquePositionToken(pos PositionVector, evalID int64) string {
	h := sha256.New()
	fmt.Fprintf(h, "eval:%d;", evalID)
	keys := make([]StoreKey, 0, len(pos.Entries))
	for k := range pos.Entries {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b StoreKey) int {
		if a.Store != b.Store {
			return strings.Compare(a.Store, b.Store)
		}
		return strings.Compare(a.Table, b.Table)
	})
	for _, k := range keys {
		fmt.Fprintf(h, "%s.%s=%d;", k.Store, k.Table, pos.Entries[k])
	}
	return "pos_" + hex.EncodeToString(h.Sum(nil))[:16]
}
