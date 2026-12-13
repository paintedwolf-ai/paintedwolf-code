package sourcenav

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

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
	sessionEpoch   uint64
	turnEpoch      uint64
	readUnit       *turnUnitKey
	areaKey        *sessionAreaKey
	deliveredReads []deliveredReadRecord
}

// HasNote reports whether a winning navigation note was prepared for OAR projection.
func (p PendingNote) HasNote() bool {
	return p.Note.Policy != ""
}

// Service evaluates CT04 source navigation policies deterministically with
// bounded foreground work, lock-free parsing/reach/publication, monotonic
// session/turn epoch fencing, per-turn read deduplication, and serialized
// per-session first-area claims.
type Service struct {
	mu            sync.Mutex
	captures      *navcapture.CaptureIndex
	manifests     ManifestProvider
	publisher     ReachPublisher
	sessionEpoch  map[string]uint64
	turnEpoch     map[string]uint64
	activeTurn    map[string]string
	delivered     map[turnReadKey]lineSet
	emittedReads  map[turnUnitKey]struct{}
	inFlightReads map[turnUnitKey]struct{}
	emittedAreas  map[sessionAreaKey]struct{}
	inFlightAreas map[sessionAreaKey]struct{}
}

// NewService constructs a Service bound to optional catalog captures, manifest
// provider, and progressive reach publisher (CT05).
func NewService(captures *navcapture.CaptureIndex, manifests ManifestProvider, publisher ReachPublisher) *Service {
	return &Service{
		captures:      captures,
		manifests:     manifests,
		publisher:     publisher,
		sessionEpoch:  make(map[string]uint64),
		turnEpoch:     make(map[string]uint64),
		activeTurn:    make(map[string]string),
		delivered:     make(map[turnReadKey]lineSet),
		emittedReads:  make(map[turnUnitKey]struct{}),
		inFlightReads: make(map[turnUnitKey]struct{}),
		emittedAreas:  make(map[sessionAreaKey]struct{}),
		inFlightAreas: make(map[sessionAreaKey]struct{}),
	}
}

// Prepare evaluates the winning navigation candidate without holding the shared
// service mutex across parsing, manifest reads, reach queries, or publication.
// Returns (pending, true) whenever either a winning note or delivered read
// lines require settlement via Settle after OAR evaluation and delivery.
func (s *Service) Prepare(ctx context.Context, in EvaluateInput) (PendingNote, bool) {
	if s == nil || in.Observation.Empty() {
		return PendingNote{}, false
	}
	budget := in.ForegroundBudget
	if budget <= 0 {
		budget = DefaultForegroundBudget
	}
	evalCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	deliveredReads := collectDeliveredReads(in)

	// Snapshot read/area dedup state and epochs briefly; release mutex before I/O or parsing.
	sessEpoch, turnEpoch, priorDelivered, claimedReads, claimedAreas := s.snapshotState(in)

	pending := PendingNote{
		sessionID:      in.SessionID,
		turnID:         in.TurnID,
		sessionEpoch:   sessEpoch,
		turnEpoch:      turnEpoch,
		deliveredReads: deliveredReads,
	}

	// Priority 1: SOURCE_WRITE_CALLS (changed callable declarations).
	if !in.DisabledPolicies[PolicyWriteCalls] && len(in.Observation.Writes) > 0 {
		if note, ok := evaluateWriteCalls(evalCtx, in, s.captures, s.manifests, s.publisher); ok {
			pending.Note = note
			return pending, true
		}
	}

	// Priority 2: SOURCE_READ_CONTEXT (missing enclosing name > missing boundary).
	if !in.DisabledPolicies[PolicyReadContext] && len(in.Observation.Reads) > 0 {
		if cand, ok := evaluateReadContext(evalCtx, in, priorDelivered, claimedReads); ok {
			if s.reserveRead(in.SessionID, sessEpoch, turnEpoch, cand.unitKey) {
				unitCopy := cand.unitKey
				pending.Note = Note{
					Policy:   PolicyReadContext,
					Variant:  cand.variant,
					Summary:  cand.summary,
					Path:     cand.path,
					DedupKey: fmt.Sprintf("%s|%s|%s|%s|%d-%d", cand.rootID, cand.viewID, cand.path, cand.revision, cand.unit.FirstLine, cand.unit.LastLine),
				}
				pending.readUnit = &unitCopy
				return pending, true
			}
		}
	}

	// Priority 3: SOURCE_AREA_CONTEXT (first read in an authorized directory per session).
	if !in.DisabledPolicies[PolicyAreaContext] && len(in.Observation.AreaReads) > 0 {
		if note, areaKey, ok := evaluateAreaContext(evalCtx, in, claimedAreas, s.captures, s.manifests, s.publisher); ok {
			if s.reserveArea(in.SessionID, sessEpoch, areaKey) {
				areaCopy := areaKey
				pending.Note = note
				pending.areaKey = &areaCopy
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
// linesDelivered reports whether the actual source lines reached the caller
// (false when output was replaced or failed); noteDelivered reports whether the
// prepared navigation note itself was rendered and delivered.
// Stale settlements from a cleared session or superseded turn never evict the
// active turn or recreate closed session state.
func (s *Service) Settle(pending PendingNote, linesDelivered, noteDelivered bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if pending.readUnit != nil {
		delete(s.inFlightReads, *pending.readUnit)
	}
	if pending.areaKey != nil {
		delete(s.inFlightAreas, *pending.areaKey)
	}

	// Fence against ClearSession: closed session state must never be repopulated.
	if s.sessionEpoch[pending.sessionID] != pending.sessionEpoch {
		return
	}

	// Session-wide area claims remain valid across turn advances within the same session epoch.
	if pending.areaKey != nil && noteDelivered {
		s.emittedAreas[*pending.areaKey] = struct{}{}
	}

	// Fence per-turn state against late settlement from a superseded turn.
	if s.turnEpoch[pending.sessionID] != pending.turnEpoch {
		return
	}

	if linesDelivered {
		for _, rec := range pending.deliveredReads {
			s.delivered[rec.key] = s.delivered[rec.key].withRange(rec.firstLine, rec.lastLine)
		}
	}
	if pending.readUnit != nil && noteDelivered {
		s.emittedReads[*pending.readUnit] = struct{}{}
	}
}

// ClearSession removes all per-session and per-turn navigation state and
// advances the session epoch so any in-flight late settlement cannot repopulate
// closed state.
func (s *Service) ClearSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionEpoch[sessionID]++
	s.turnEpoch[sessionID]++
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

	s.advanceTurnLocked(in.SessionID, in.TurnID)
	sessEpoch := s.sessionEpoch[in.SessionID]
	tEpoch := s.turnEpoch[in.SessionID]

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
	return sessEpoch, tEpoch, prior, reads, areas
}

func (s *Service) reserveRead(sessionID string, sessEpoch, turnEpoch uint64, k turnUnitKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionEpoch[sessionID] != sessEpoch || s.turnEpoch[sessionID] != turnEpoch {
		return false
	}
	if _, done := s.emittedReads[k]; done {
		return false
	}
	if _, busy := s.inFlightReads[k]; busy {
		return false
	}
	s.inFlightReads[k] = struct{}{}
	return true
}

func (s *Service) reserveArea(sessionID string, sessEpoch uint64, k sessionAreaKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sessionEpoch[sessionID] != sessEpoch {
		return false
	}
	if _, done := s.emittedAreas[k]; done {
		return false
	}
	if _, busy := s.inFlightAreas[k]; busy {
		return false
	}
	s.inFlightAreas[k] = struct{}{}
	return true
}

// advanceTurnLocked evicts completed turn state when Prepare observes a new TurnID.
func (s *Service) advanceTurnLocked(sessionID, turnID string) {
	if sessionID == "" || turnID == "" {
		return
	}
	prev, ok := s.activeTurn[sessionID]
	if ok && prev != "" && prev != turnID {
		s.turnEpoch[sessionID]++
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
