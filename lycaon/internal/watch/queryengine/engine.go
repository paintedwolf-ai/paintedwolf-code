package queryengine

import (
	"context"
	"crypto/sha256"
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
	Handle      string
	WatchID     string
	ProjectID   string
	SessionID   string
	Persistable bool
	BootID      string
	Rows        []Row
	PinnedCount int
	ExpiresAt   time.Time
	Consumed    bool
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
	DeliveryParked bool
	ParkedEnvelopes []DeliveryEnvelope
	PinnedCount    int
	Counts         RetentionCounts
	EvaluationCount int64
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
	onDelivery   func(DeliveryEnvelope)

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
	OnDelivery  func(DeliveryEnvelope)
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
					Detail: ee.Error(),
				},
			}, nil
		}
		return PreviewResult{
			Admitted: false,
			Refusal: &sqlshape.Refusal{
				Code:   "WATCH_QUERY_UNWATCHABLE",
				Reason: sqlshape.RefusalInvalidSQL,
				Detail: evalErr.Error(),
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

	// Read watermark atomically with pin reservation.
	wmPos, occWM, err := e.evaluator.ReadWatermark(ctx, in.Route, analysis)
	if err != nil {
		if analysis.HasObservedInput {
			_ = e.evaluator.ReleaseObservedInterest(ctx, in.WatchID)
		}
		return RegisterResult{}, nil, err
	}
	for k, rev := range observedWM {
		if rev > wmPos.Entries[k] {
			wmPos.Entries[k] = rev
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
		Position:       wmPos,
		CatalogVersion: in.Route.CatalogVersion,
		LastBootID:     e.bootID,
		AnchorTime:     now,
		Armed:          true,
		Multiset:       RowMultiset{},
		Keyed:          KeyedMap{},
	}

	// Initialize occurrence cursor from --since (SD21 §5).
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

	// Step 2: initial reconciling evaluation.
	fire, evalRefusal, evalErr := e.runReconcilingEval(ctx, sub)
	if evalRefusal != nil || evalErr != nil {
		// Release observed interest and pin on failed registration (SD21 §7).
		if analysis.HasObservedInput {
			_ = e.evaluator.ReleaseObservedInterest(ctx, in.WatchID)
		}
		return RegisterResult{}, evalRefusal, evalErr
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
	if !sub.ExpiresAt.IsZero() && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindWatchExpiry, sub.WatchID, sub.ExpiresAt)
	}
	if sub.DueAt != nil && sub.State != StateTerminal {
		e.deadlines.Upsert(watch.KindSubscriptionDue, sub.WatchID, *sub.DueAt)
	}
	e.mu.Unlock()

	if fire != nil && e.onDelivery != nil {
		e.onDelivery(*fire)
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

// Cancel terminates a subscription and releases all pins and observed interests.
func (e *Engine) Cancel(ctx context.Context, watchID string) error {
	e.mu.Lock()
	sub, ok := e.subsByID[watchID]
	if !ok || sub.State == StateTerminal {
		e.mu.Unlock()
		return nil
	}
	sub.State = StateTerminal
	sub.Terminal = TerminalCanceled
	sub.PendingEval = false
	released := e.releaseSubscriptionPinsLocked(sub)
	e.deadlines.Remove(watch.KindWatchExpiry, sub.WatchID)
	e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
	hasObs := sub.Analysis != nil && sub.Analysis.HasObservedInput
	projectID := sub.Route.ProjectID
	e.mu.Unlock()

	if hasObs && e.evaluator != nil {
		_ = e.evaluator.ReleaseObservedInterest(ctx, watchID)
	}
	if released > 0 {
		e.drainParkedDeliveries(projectID)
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
				sub.State = StateTerminal
				sub.Terminal = TerminalExpired
				sub.PendingEval = false
				released := e.releaseSubscriptionPinsLocked(sub)
				e.deadlines.Remove(watch.KindSubscriptionDue, sub.WatchID)
				projectID := sub.Route.ProjectID
				hasObs := sub.Analysis != nil && sub.Analysis.HasObservedInput
				e.mu.Unlock()
				if hasObs && e.evaluator != nil {
					_ = e.evaluator.ReleaseObservedInterest(ctx, sub.WatchID)
				}
				if released > 0 {
					e.drainParkedDeliveries(projectID)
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

// RecoverOnBoot assigns a new boot identity and schedules every live
// subscription to evaluate once against its committed state without replaying
// occurrences or dropping pins (SD21 §3, §10).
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

// ReadRetrievalHandle retrieves omitted rows for handle, checking lifetime and
// non-persistable boot validity, and releases pins on read (SD21 §13).
func (e *Engine) ReadRetrievalHandle(handle string, sessionID string) ([]Row, error) {
	e.mu.Lock()
	entry, ok := e.retrievals[handle]
	if !ok || entry.Consumed {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	if !e.clock.Now().Before(entry.ExpiresAt) {
		e.expireRetrievalLocked(entry)
		projectID := entry.ProjectID
		e.mu.Unlock()
		e.drainParkedDeliveries(projectID)
		return nil, ErrEvidenceExpired
	}
	if !entry.Persistable && entry.BootID != e.bootID {
		e.expireRetrievalLocked(entry)
		projectID := entry.ProjectID
		e.mu.Unlock()
		e.drainParkedDeliveries(projectID)
		return nil, ErrEvidenceExpired
	}
	if entry.SessionID != "" && sessionID != "" && entry.SessionID != sessionID {
		e.mu.Unlock()
		return nil, ErrEvidenceExpired
	}
	rows := slices.Clone(entry.Rows)
	entry.Consumed = true
	released := entry.PinnedCount
	entry.PinnedCount = 0
	if released > 0 {
		e.projectPins[entry.ProjectID] -= released
		if e.projectPins[entry.ProjectID] < 0 {
			e.projectPins[entry.ProjectID] = 0
		}
		if sub, ok := e.subsByID[entry.WatchID]; ok {
			sub.PinnedCount -= released
			if sub.PinnedCount < 0 {
				sub.PinnedCount = 0
			}
		}
	}
	projectID := entry.ProjectID
	e.mu.Unlock()

	if released > 0 {
		e.drainParkedDeliveries(projectID)
	}
	return rows, nil
}

func (e *Engine) expireRetrievalLocked(entry *RetrievalEntry) {
	entry.Consumed = true
	if entry.PinnedCount > 0 {
		e.projectPins[entry.ProjectID] -= entry.PinnedCount
		if e.projectPins[entry.ProjectID] < 0 {
			e.projectPins[entry.ProjectID] = 0
		}
		if sub, ok := e.subsByID[entry.WatchID]; ok {
			sub.PinnedCount -= entry.PinnedCount
			if sub.PinnedCount < 0 {
				sub.PinnedCount = 0
			}
		}
		entry.PinnedCount = 0
	}
}

func (e *Engine) releaseSubscriptionPinsLocked(sub *Subscription) int {
	released := sub.PinnedCount
	sub.PinnedCount = 0
	for _, entry := range e.retrievals {
		if entry.WatchID == sub.WatchID && !entry.Consumed {
			entry.Consumed = true
			entry.PinnedCount = 0
		}
	}
	if released > 0 {
		e.projectPins[sub.Route.ProjectID] -= released
		if e.projectPins[sub.Route.ProjectID] < 0 {
			e.projectPins[sub.Route.ProjectID] = 0
		}
	}
	return released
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
