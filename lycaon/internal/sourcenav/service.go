package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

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
}

// HasNote reports whether a winning navigation note with a nonblank summary was
// prepared for OAR projection.
func (p PendingNote) HasNote() bool {
	return strings.TrimSpace(p.Note.Policy) != "" && strings.TrimSpace(p.Note.Summary) != ""
}

const defaultForegroundMaxParseFiles = 8

type prepKey struct {
	sessionID string
	scopeID   string
	rootID    string
	viewID    string
	revision  uint64
	family    string
}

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
	activePreps   map[prepKey]*navcapture.ReachPreparation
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
		activePreps:   make(map[prepKey]*navcapture.ReachPreparation),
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

func (s *Service) preparePreparsedReadContext(ctx context.Context, in EvaluateInput, deliveredReads []deliveredReadRecord) (PendingNote, bool) {
	if ctx.Err() != nil || in.DisabledPolicies[PolicyReadContext] || len(in.Observation.Reads) == 0 {
		return s.deliveredOnlyPending(in, deliveredReads)
	}
	hasParsed := false
	for _, w := range in.Observation.Reads {
		if w.ParsedUnits != nil {
			hasParsed = true
			break
		}
	}
	if !hasParsed {
		return s.deliveredOnlyPending(in, deliveredReads)
	}
	sessGen, tGen, priorDelivered, claimedReads, _ := s.snapshotState(in)
	pending := PendingNote{
		sessionID:      in.SessionID,
		turnID:         in.TurnID,
		sessionGen:     sessGen,
		turnGen:        tGen,
		deliveredReads: deliveredReads,
	}
	if cand, ok := evaluateReadContext(ctx, in, priorDelivered, claimedReads, true); ok && strings.TrimSpace(cand.summary) != "" {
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
			return pending, true
		}
	}
	if len(deliveredReads) > 0 {
		return pending, true
	}
	return PendingNote{}, false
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
	budget := in.ForegroundBudget
	if budget <= 0 || budget > DefaultForegroundBudget {
		budget = DefaultForegroundBudget
	}
	// Account for optional capture work separately from intervening ordinary
	// tool or settlement time. When optional budget is exhausted, never start new
	// parsing or I/O; still allow pure in-memory formatting of already-succeeded
	// ParsedUnits from Phase 1 while preserving delivered-line settlement.
	remaining := budget - in.Observation.CaptureWorkElapsed
	if remaining <= 0 {
		return s.preparePreparsedReadContext(ctx, in, deliveredReads)
	}
	now := time.Now()
	deadline := now.Add(remaining)
	if in.Observation.CaptureWorkElapsed == 0 && !in.Observation.CaptureDeadline.IsZero() && in.Observation.CaptureDeadline.Before(deadline) {
		deadline = in.Observation.CaptureDeadline
	}
	if !now.Before(deadline) {
		return s.preparePreparsedReadContext(ctx, in, deliveredReads)
	}
	evalCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if evalCtx.Err() != nil {
		return s.preparePreparsedReadContext(ctx, in, deliveredReads)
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

	startBg := func(req navcapture.ReachRequest) {
		s.ensureBackgroundPreparation(ctx, in.SessionID, sessGen, req)
	}

	// Priority 1: SOURCE_WRITE_CALLS (changed callable declarations).
	if evalCtx.Err() == nil && !in.DisabledPolicies[PolicyWriteCalls] && len(in.Observation.Writes) > 0 {
		if note, ok := evaluateWriteCalls(ctx, evalCtx, in, s.captures, s.manifests, s.publisher, startBg); ok && ctx.Err() == nil && strings.TrimSpace(note.Summary) != "" {
			pending.Note = note
			return pending, true
		}
	}

	// Priority 2: SOURCE_READ_CONTEXT (missing enclosing name > missing boundary).
	if evalCtx.Err() == nil && !in.DisabledPolicies[PolicyReadContext] && len(in.Observation.Reads) > 0 {
		if cand, ok := evaluateReadContext(evalCtx, in, priorDelivered, claimedReads, false); ok && evalCtx.Err() == nil && strings.TrimSpace(cand.summary) != "" {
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
				return pending, true
			}
		}
	}

	// Priority 3: SOURCE_AREA_CONTEXT (first read in an authorized directory per session).
	if evalCtx.Err() == nil && !in.DisabledPolicies[PolicyAreaContext] && len(in.Observation.AreaReads) > 0 {
		if note, areaKey, ok := evaluateAreaContext(ctx, evalCtx, in, claimedAreas, s.captures, s.manifests, s.publisher, startBg); ok && ctx.Err() == nil && strings.TrimSpace(note.Summary) != "" {
			if tok, reserved := s.reserveArea(in.SessionID, sessGen, areaKey); reserved {
				areaCopy := areaKey
				pending.Note = note
				pending.areaKey = &areaCopy
				pending.areaToken = tok
				return pending, true
			}
		}
	}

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
	var toUnsub []*navcapture.ReachPreparation
	for k, prep := range s.activePreps {
		if k.sessionID == sessionID {
			toUnsub = append(toUnsub, prep)
			delete(s.activePreps, k)
		}
	}
	s.mu.Unlock()

	// Unsubscribe outside the shared state lock.
	for _, prep := range toUnsub {
		if prep != nil {
			prep.Unsubscribe()
		}
	}
}

func (s *Service) ensureBackgroundPreparation(ctx context.Context, sessionID string, sessGen uint64, req navcapture.ReachRequest) {
	if s == nil || s.captures == nil || len(req.Manifest.Files) == 0 || ctx.Err() != nil {
		return
	}
	key := prepKey{
		sessionID: sessionID,
		scopeID:   req.Manifest.ScopeID,
		rootID:    req.Manifest.RootID,
		viewID:    req.Manifest.ViewID,
		revision:  req.Manifest.Revision,
		family:    req.Language,
	}
	s.mu.Lock()
	if curGen, active := s.sessionGen[sessionID]; !active || curGen != sessGen {
		s.mu.Unlock()
		return
	}
	if _, exists := s.activePreps[key]; exists {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	// Start background preparation outside the shared state lock. Detach from
	// caller cancellation so admitted warming continues past Prepare's return;
	// ClearSession owns cancellation via prep.Unsubscribe.
	req.MaxParseFiles = 0
	prep := s.captures.StartPreparation(context.WithoutCancel(ctx), req)

	s.mu.Lock()
	if curGen, active := s.sessionGen[sessionID]; !active || curGen != sessGen {
		s.mu.Unlock()
		prep.Unsubscribe()
		return
	}
	if _, exists := s.activePreps[key]; exists {
		s.mu.Unlock()
		prep.Unsubscribe()
		return
	}
	s.activePreps[key] = prep
	s.mu.Unlock()

	go func() {
		<-prep.Done()
		prep.Unsubscribe()
		s.mu.Lock()
		if s.activePreps[key] == prep {
			delete(s.activePreps, key)
		}
		s.mu.Unlock()
	}()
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
