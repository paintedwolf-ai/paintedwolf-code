package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
)

type turnReadKey struct {
	sessionID string
	turnID    string
	callerID  string
	rootID    string
	viewID    string
	path      string
	revision  string
}

type turnUnitKey struct {
	sessionID string
	turnID    string
	callerID  string
	rootID    string
	viewID    string
	path      string
	revision  string
	firstLine int
	lastLine  int
}

type sessionAreaKey struct {
	sessionID string
	rootID    string
	viewID    string
	dir       string
}

type deliveredReadRecord struct {
	key       turnReadKey
	firstLine int
	lastLine  int
}

// PendingNote holds a prepared navigation candidate and any delivered read
// records whose deduplication claims are held in-flight until Settle observes
// whether the source lines and/or navigation note were actually delivered.
type PendingNote struct {
	Note           Note
	sessionID      string
	turnID         string
	sessionGen     uint64
	turnGen        uint64
	readUnit       *turnUnitKey
	readToken      uint64
	areaKey        *sessionAreaKey
	areaToken      uint64
	deliveredReads []deliveredReadRecord
	reach          *reachDelivery
}

// HasNote reports whether a winning navigation note with a nonblank summary was
// prepared for OAR projection.
func (p PendingNote) HasNote() bool {
	return strings.TrimSpace(p.Note.Policy) != "" && strings.TrimSpace(p.Note.Summary) != ""
}

// DefaultForegroundMaxParseFiles bounds synchronous cold analysis per selection.
const DefaultForegroundMaxParseFiles = 8

// Service evaluates CT04 source navigation policies deterministically with
// bounded foreground work, lock-free parsing/reach/publication, monotonic
// global generation fencing (zero closed-session retention), per-turn read
// deduplication, and serialized per-session first-area claims.
type Service struct {
	mu            sync.Mutex
	captures      *navcapture.CaptureIndex
	manifests     ManifestProvider
	publisher     ReachPublisher
	nextGen       uint64
	sessionGen    map[string]uint64
	turnGen       map[string]uint64
	activeTurn    map[string]string
	delivered     map[turnReadKey]lineSet
	emittedReads  map[turnUnitKey]struct{}
	inFlightReads map[turnUnitKey]uint64
	emittedAreas  map[sessionAreaKey]struct{}
	inFlightAreas map[sessionAreaKey]uint64
	activePreps   map[*reachDelivery]struct{}
}

// NewService constructs a Service bound to optional catalog captures, manifest
// provider, and progressive reach publisher (CT05).
func NewService(captures *navcapture.CaptureIndex, manifests ManifestProvider, publisher ReachPublisher) *Service {
	return &Service{
		captures:      captures,
		manifests:     manifests,
		publisher:     publisher,
		sessionGen:    make(map[string]uint64),
		turnGen:       make(map[string]uint64),
		activeTurn:    make(map[string]string),
		delivered:     make(map[turnReadKey]lineSet),
		emittedReads:  make(map[turnUnitKey]struct{}),
		inFlightReads: make(map[turnUnitKey]uint64),
		emittedAreas:  make(map[sessionAreaKey]struct{}),
		inFlightAreas: make(map[sessionAreaKey]uint64),
		activePreps:   make(map[*reachDelivery]struct{}),
	}
}

func (s *Service) deliveredOnlyPending(in EvaluateInput, deliveredReads []deliveredReadRecord) (PendingNote, bool) {
	if len(deliveredReads) == 0 {
		return PendingNote{}, false
	}
	sessGen, tGen, _, _, _ := s.snapshotState(in)
	return PendingNote{
		sessionID:      in.SessionID,
		turnID:         in.TurnID,
		sessionGen:     sessGen,
		turnGen:        tGen,
		deliveredReads: deliveredReads,
	}, true
}

type foregroundClockKey struct{}
type foregroundClock struct {
	started      time.Time
	now          func() time.Time
	withDeadline func(context.Context, time.Time) (context.Context, context.CancelFunc)
}

// WithForegroundClock starts a foreground stage on one clock for admission,
// elapsed work, and the deadline. Background subscriptions use their own budget.
// An incomplete pair would mix clock domains, so leave the parent unchanged.
func WithForegroundClock(ctx context.Context, now func() time.Time, withDeadline func(context.Context, time.Time) (context.Context, context.CancelFunc)) context.Context {
	if now == nil || withDeadline == nil {
		return ctx
	}
	return context.WithValue(ctx, foregroundClockKey{}, foregroundClock{now: now, withDeadline: withDeadline, started: now()})
}

func clockFor(ctx context.Context) foregroundClock {
	if c, ok := ctx.Value(foregroundClockKey{}).(foregroundClock); ok {
		return c
	}
	return foregroundClock{now: time.Now, withDeadline: context.WithDeadline}
}

// ForegroundNow measures only active navigation work on this invocation.
func ForegroundNow(ctx context.Context) time.Time { return clockFor(ctx).now() }

// ForegroundElapsed measures a stage admitted by ForegroundBudget.Begin,
// including deadline setup but excluding idle time between stages.
func ForegroundElapsed(ctx context.Context) time.Duration {
	clock, bound := ctx.Value(foregroundClockKey{}).(foregroundClock)
	if !bound {
		return 0
	}
	return clock.now().Sub(clock.started)
}

// ForegroundActive also detects expiration before a timer callback runs.
func ForegroundActive(ctx context.Context) bool {
	deadline, limited := ctx.Deadline()
	return ctx.Err() == nil && (!limited || ForegroundNow(ctx).Before(deadline))
}

// ForegroundBudget limits optional work. Reserve protects later stages,
// while Limit bounds just this stage. Zero uses the full available budget.
type ForegroundBudget struct {
	Total, Reserve, Limit time.Duration
}

// Begin honors an earlier first-capture deadline. Once work has been charged,
// ordinary tool execution and settlement between stages do not spend budget.
func (b ForegroundBudget) Begin(ctx context.Context, nav *guidance.SourceNavObservation) (context.Context, context.CancelFunc, bool) {
	if nav == nil || !ForegroundActive(ctx) {
		return nil, nil, false
	}
	if b.Total <= 0 || b.Total > DefaultForegroundBudget {
		b.Total = DefaultForegroundBudget
	}
	if nav.CaptureWorkElapsed < 0 || nav.CaptureWorkElapsed >= b.Total {
		return nil, nil, false
	}
	available := b.Total - nav.CaptureWorkElapsed
	remaining := available - max(0, b.Reserve)
	if remaining <= 0 {
		return nil, nil, false
	}
	if b.Limit > 0 {
		remaining = min(remaining, b.Limit)
	}
	clock := clockFor(ctx)
	ctx = WithForegroundClock(ctx, clock.now, clock.withDeadline)
	now := clockFor(ctx).started
	if nav.CaptureDeadline.IsZero() {
		nav.CaptureDeadline = now.Add(available)
	}
	deadline := now.Add(remaining)
	if nav.CaptureWorkElapsed == 0 && nav.CaptureDeadline.Before(deadline) {
		deadline = nav.CaptureDeadline
	}
	if !now.Before(deadline) {
		return nil, nil, false
	}
	child, cancel := clock.withDeadline(ctx, deadline)
	return child, cancel, true
}

// Prepare evaluates the winning navigation candidate without holding the shared
// service mutex across parsing, manifest reads, reach queries, or publication.
// Returns (pending, true) whenever either a winning note or delivered read
// lines require settlement via Settle after OAR evaluation and delivery.
func (s *Service) Prepare(ctx context.Context, in EvaluateInput) (PendingNote, bool) {
	if s == nil || in.Observation.Empty() {
		return PendingNote{}, false
	}
	deliveredReads := collectDeliveredReads(in)
	evalCtx, cancel, admitted := (ForegroundBudget{Total: in.ForegroundBudget}).Begin(ctx, &in.Observation)
	if !admitted {
		return s.deliveredOnlyPending(in, deliveredReads)
	}
	defer cancel()
	available := guidance.AdvisoryDeliveryMetaFromContext(evalCtx).Budget.RemainingFor(MaxNoteBytes, true)
	if !ForegroundActive(evalCtx) || available <= 0 {
		return s.deliveredOnlyPending(in, deliveredReads)
	}
	if progress, ok := s.publisher.(progressivePublisher); ok && available == MaxNoteBytes-1 {
		if progress.CanProgressReach(evalCtx, in) {
			// Reserve 15 of 25 ms before each cold parse. On the slowest
			// fixtures allow ~8 ms for parsing, plus the ~7 ms envelope
			// measured for a warm note including output publication.
			in.coldParseReserve = DefaultForegroundBudget * 3 / 5
		}
	}

	// Snapshot read/area dedup state and generations briefly; release mutex before I/O or parsing.
	sessGen, tGen, priorDelivered, claimedReads, claimedAreas := s.snapshotState(in)

	pending := PendingNote{
		sessionID:      in.SessionID,
		turnID:         in.TurnID,
		sessionGen:     sessGen,
		turnGen:        tGen,
		deliveredReads: deliveredReads,
	}

	publish := func(req navcapture.ReachRequest, list ReachListInput) PublishedReach {
		pending.reach = s.stageReach(evalCtx, in, sessGen, req, list)
		if pending.reach == nil {
			return PublishedReach{}
		}
		return pending.reach.view
	}
	discard := func() {
		if pending.reach != nil {
			s.settleReach(pending.reach, false)
			pending.reach = nil
		}
	}

	// Priority 1: SOURCE_WRITE_CALLS (changed callable declarations).
	if evalCtx.Err() == nil && !in.DisabledPolicies[PolicyWriteCalls] && len(in.Observation.Writes) > 0 {
		if note, ok := evaluateWriteCalls(ctx, evalCtx, in, s.captures, s.manifests, publish); ok && ForegroundActive(evalCtx) && strings.TrimSpace(note.Summary) != "" {
			pending.Note = note
			return s.finalize(evalCtx, pending)
		}
	}

	discard()
	// Priority 2: SOURCE_READ_CONTEXT (missing enclosing name > missing boundary).
	if evalCtx.Err() == nil && !in.DisabledPolicies[PolicyReadContext] && len(in.Observation.Reads) > 0 {
		if cand, ok := evaluateReadContext(evalCtx, in, priorDelivered, claimedReads); ok && evalCtx.Err() == nil && strings.TrimSpace(cand.summary) != "" {
			if tok, reserved := s.reserveRead(in.SessionID, sessGen, tGen, cand.unitKey); reserved {
				unitCopy := cand.unitKey
				pending.Note = Note{
					Policy:        PolicyReadContext,
					Variant:       cand.variant,
					Summary:       cand.summary,
					Path:          cand.path,
					DedupKey:      fmt.Sprintf("%s|%s|%s|%s|%d-%d", cand.rootID, cand.viewID, cand.path, cand.revision, cand.unit.FirstLine, cand.unit.LastLine),
					UnitFirstLine: cand.unit.FirstLine,
					UnitLastLine:  cand.unit.LastLine,
				}
				pending.readUnit = &unitCopy
				pending.readToken = tok
				return s.finalize(evalCtx, pending)
			}
		}
	}

	// Priority 3: SOURCE_AREA_CONTEXT (first read in an authorized directory per session).
	if evalCtx.Err() == nil && !in.DisabledPolicies[PolicyAreaContext] && len(in.Observation.AreaReads) > 0 {
		if note, areaKey, ok := evaluateAreaContext(ctx, evalCtx, in, claimedAreas, s.captures, s.manifests, publish); ok && ForegroundActive(evalCtx) && strings.TrimSpace(note.Summary) != "" {
			if tok, reserved := s.reserveArea(in.SessionID, sessGen, areaKey); reserved {
				areaCopy := areaKey
				pending.Note = note
				pending.areaKey = &areaCopy
				pending.areaToken = tok
				return s.finalize(evalCtx, pending)
			}
		}
	}

	discard()
	if len(deliveredReads) > 0 {
		return pending, true
	}
	return PendingNote{}, false
}

// Settle finalizes a prepared candidate after OAR selection and delivery.
// Session ownership is verified before touching area reservations, and both
// session and turn ownership are verified before touching read reservations
// or per-turn state. Stale settlements cannot disturb active reservations,
// evict the active turn, or recreate closed session state.
func (s *Service) Settle(pending PendingNote, linesDelivered, noteDelivered bool) {
	if s == nil {
		return
	}
	if pending.reach != nil {
		defer s.settleReach(pending.reach, noteDelivered)
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// Verify session ownership BEFORE touching any reservation or state.
	curSessGen, active := s.sessionGen[pending.sessionID]
	if !active || curSessGen != pending.sessionGen {
		return
	}

	// Session-wide area claims remain valid across turn advances within the same session generation.
	if pending.areaKey != nil {
		if owner, ok := s.inFlightAreas[*pending.areaKey]; ok && owner == pending.areaToken {
			delete(s.inFlightAreas, *pending.areaKey)
			if noteDelivered {
				s.emittedAreas[*pending.areaKey] = struct{}{}
			}
		}
	}

	// Verify turn ownership BEFORE touching read reservations or per-turn state.
	curTurnGen, turnActive := s.turnGen[pending.sessionID]
	if !turnActive || curTurnGen != pending.turnGen {
		return
	}

	if linesDelivered {
		for _, rec := range pending.deliveredReads {
			s.delivered[rec.key] = s.delivered[rec.key].withRange(rec.firstLine, rec.lastLine)
		}
	}
	if pending.readUnit != nil {
		if owner, ok := s.inFlightReads[*pending.readUnit]; ok && owner == pending.readToken {
			delete(s.inFlightReads, *pending.readUnit)
			if noteDelivered {
				s.emittedReads[*pending.readUnit] = struct{}{}
			}
		}
	}
}

// ClearSession drops all state for sessionID without retaining any per-session
// history. Any reopened session receives a strictly newer global generation, so
// stale settlements and stale background preparations are ignored cleanly.
func (s *Service) ClearSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	delete(s.sessionGen, sessionID)
	delete(s.turnGen, sessionID)
	delete(s.activeTurn, sessionID)
	s.evictSessionTurnDataLocked(sessionID, "")
	for k := range s.emittedAreas {
		if k.sessionID == sessionID {
			delete(s.emittedAreas, k)
		}
	}
	for k := range s.inFlightAreas {
		if k.sessionID == sessionID {
			delete(s.inFlightAreas, k)
		}
	}
	var revoked []*reachDelivery
	for delivery := range s.activePreps {
		if delivery.sessionID == sessionID {
			delete(s.activePreps, delivery)
			delivery.cancel()
			revoked = append(revoked, delivery)
		}
	}
	s.mu.Unlock()
	s.captures.ClearBindings(sessionID)
	for _, d := range revoked {
		d.withdraw()
	}
}

func (s *Service) nextGenerationLocked() uint64 {
	s.nextGen++
	return s.nextGen
}

func (s *Service) snapshotState(in EvaluateInput) (
	uint64,
	uint64,
	map[turnReadKey]lineSet,
	map[turnUnitKey]struct{},
	map[sessionAreaKey]struct{},
) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sessGen, ok := s.sessionGen[in.SessionID]
	if !ok {
		sessGen = s.nextGenerationLocked()
		s.sessionGen[in.SessionID] = sessGen
		s.turnGen[in.SessionID] = s.nextGenerationLocked()
	}
	s.advanceTurnLocked(in.SessionID, in.TurnID)
	tGen := s.turnGen[in.SessionID]

	prior := make(map[turnReadKey]lineSet)
	for k, v := range s.delivered {
		if k.sessionID == in.SessionID && k.turnID == in.TurnID && k.callerID == in.CallerID {
			prior[k] = append(lineSet(nil), v...)
		}
	}
	reads := make(map[turnUnitKey]struct{})
	for k := range s.emittedReads {
		if k.sessionID == in.SessionID && k.turnID == in.TurnID && k.callerID == in.CallerID {
			reads[k] = struct{}{}
		}
	}
	for k := range s.inFlightReads {
		if k.sessionID == in.SessionID && k.turnID == in.TurnID && k.callerID == in.CallerID {
			reads[k] = struct{}{}
		}
	}
	areas := make(map[sessionAreaKey]struct{})
	for k := range s.emittedAreas {
		if k.sessionID == in.SessionID {
			areas[k] = struct{}{}
		}
	}
	for k := range s.inFlightAreas {
		if k.sessionID == in.SessionID {
			areas[k] = struct{}{}
		}
	}
	return sessGen, tGen, prior, reads, areas
}

func (s *Service) reserveRead(sessionID string, sessGen, tGen uint64, k turnUnitKey) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if curSess, ok := s.sessionGen[sessionID]; !ok || curSess != sessGen {
		return 0, false
	}
	if curTurn, ok := s.turnGen[sessionID]; !ok || curTurn != tGen {
		return 0, false
	}
	if _, done := s.emittedReads[k]; done {
		return 0, false
	}
	if _, busy := s.inFlightReads[k]; busy {
		return 0, false
	}
	tok := s.nextGenerationLocked()
	s.inFlightReads[k] = tok
	return tok, true
}

func (s *Service) reserveArea(sessionID string, sessGen uint64, k sessionAreaKey) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if curSess, ok := s.sessionGen[sessionID]; !ok || curSess != sessGen {
		return 0, false
	}
	if _, done := s.emittedAreas[k]; done {
		return 0, false
	}
	if _, busy := s.inFlightAreas[k]; busy {
		return 0, false
	}
	tok := s.nextGenerationLocked()
	s.inFlightAreas[k] = tok
	return tok, true
}

// advanceTurnLocked evicts completed turn state when Prepare observes a new TurnID.
func (s *Service) advanceTurnLocked(sessionID, turnID string) {
	if sessionID == "" || turnID == "" {
		return
	}
	prev, ok := s.activeTurn[sessionID]
	if ok && prev != "" && prev != turnID {
		s.turnGen[sessionID] = s.nextGenerationLocked()
		s.evictSessionTurnDataLocked(sessionID, turnID)
	}
	s.activeTurn[sessionID] = turnID
}

func (s *Service) evictSessionTurnDataLocked(sessionID, keepTurnID string) {
	for k := range s.delivered {
		if k.sessionID == sessionID && (keepTurnID == "" || k.turnID != keepTurnID) {
			delete(s.delivered, k)
		}
	}
	for k := range s.emittedReads {
		if k.sessionID == sessionID && (keepTurnID == "" || k.turnID != keepTurnID) {
			delete(s.emittedReads, k)
		}
	}
	for k := range s.inFlightReads {
		if k.sessionID == sessionID && (keepTurnID == "" || k.turnID != keepTurnID) {
			delete(s.inFlightReads, k)
		}
	}
}

func collectDeliveredReads(in EvaluateInput) []deliveredReadRecord {
	if len(in.Observation.Reads) == 0 {
		return nil
	}
	out := make([]deliveredReadRecord, 0, len(in.Observation.Reads))
	for _, w := range in.Observation.Reads {
		if w.Clipped || w.FirstLine < 1 || w.LastLine < w.FirstLine {
			continue
		}
		if w.Path == "" || strings.TrimSpace(w.Revision) == "" {
			continue
		}
		out = append(out, deliveredReadRecord{
			key: turnReadKey{
				sessionID: in.SessionID,
				turnID:    in.TurnID,
				callerID:  in.CallerID,
				rootID:    w.RootID,
				viewID:    w.ViewID,
				path:      filepath.ToSlash(w.Path),
				revision:  w.Revision,
			},
			firstLine: w.FirstLine,
			lastLine:  w.LastLine,
		})
	}
	return out
}

// finalize fences deadline and session changes that raced publication or a
// claim. Failed optional work still records any delivered source lines.
func (s *Service) finalize(ctx context.Context, p PendingNote) (PendingNote, bool) {
	s.mu.Lock()
	active := s.sessionGen[p.sessionID] == p.sessionGen
	s.mu.Unlock()
	if active && ForegroundActive(ctx) && (p.reach == nil || strings.Contains(p.Note.Summary, p.reach.view.Path)) {
		return p, true
	}
	s.Settle(p, false, false)
	p.Note = Note{}
	p.reach = nil
	p.areaKey = nil
	p.readUnit = nil
	return p, len(p.deliveredReads) > 0
}
