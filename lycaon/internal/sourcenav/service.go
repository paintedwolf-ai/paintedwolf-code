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

// PendingNote holds a prepared candidate note whose deduplication claim is
// reserved in-flight until Settle confirms actual winning delivery or releases
// the reservation on suppression/cancellation.
type PendingNote struct {
	Note           Note
	sessionID      string
	turnID         string
	readUnit       *turnUnitKey
	areaKey        *sessionAreaKey
	deliveredReads []deliveredReadRecord
}

// Service evaluates CT04 source navigation policies deterministically with
// bounded foreground work, lock-free parsing/reach/publication, per-turn read
// deduplication, and serialized per-session first-area claims.
type Service struct {
	mu            sync.Mutex
	captures      *navcapture.CaptureIndex
	manifests     ManifestProvider
	publisher     ReachPublisher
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
// Callers must pass the returned PendingNote to Settle after OAR delivery.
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
	basePending := PendingNote{
		sessionID:      in.SessionID,
		turnID:         in.TurnID,
		deliveredReads: deliveredReads,
	}

	// Snapshot read/area dedup state briefly; release mutex before any I/O or parsing.
	priorDelivered, claimedReads, claimedAreas := s.snapshotState(in)

	// Priority 1: SOURCE_WRITE_CALLS (changed callable declarations).
	if !in.DisabledPolicies[PolicyWriteCalls] && len(in.Observation.Writes) > 0 {
		if note, ok := evaluateWriteCalls(evalCtx, in, s.captures, s.manifests, s.publisher); ok {
			basePending.Note = note
			return basePending, true
		}
	}

	// Priority 2: SOURCE_READ_CONTEXT (missing enclosing name > missing boundary).
	if !in.DisabledPolicies[PolicyReadContext] && len(in.Observation.Reads) > 0 {
		if cand, ok := evaluateReadContext(evalCtx, in, priorDelivered, claimedReads); ok {
			if s.reserveRead(cand.unitKey) {
				unitCopy := cand.unitKey
				basePending.Note = Note{
					Policy:   PolicyReadContext,
					Variant:  cand.variant,
					Summary:  cand.summary,
					Path:     cand.path,
					DedupKey: fmt.Sprintf("%s|%s|%s|%s|%d-%d", cand.rootID, cand.viewID, cand.path, cand.revision, cand.unit.FirstLine, cand.unit.LastLine),
				}
				basePending.readUnit = &unitCopy
				return basePending, true
			}
		}
	}

	// Priority 3: SOURCE_AREA_CONTEXT (first read in an authorized directory per session).
	if !in.DisabledPolicies[PolicyAreaContext] && len(in.Observation.AreaReads) > 0 {
		if note, areaKey, ok := evaluateAreaContext(evalCtx, in, claimedAreas, s.captures, s.manifests, s.publisher); ok {
			if s.reserveArea(areaKey) {
				areaCopy := areaKey
				basePending.Note = note
				basePending.areaKey = &areaCopy
				return basePending, true
			}
		}
	}

	// Even when no note wins, record delivered read lines for future same-turn suppression.
	if len(deliveredReads) > 0 {
		s.recordDeliveredReads(in.SessionID, in.TurnID, deliveredReads)
	}
	return PendingNote{}, false
}

// Settle finalizes a prepared candidate after OAR selection and delivery.
// When delivered is true, the unit/area claim is committed; otherwise the
// in-flight reservation is released so the next eligible delivery stays available.
func (s *Service) Settle(pending PendingNote, delivered bool) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.advanceTurnLocked(pending.sessionID, pending.turnID)
	for _, rec := range pending.deliveredReads {
		s.delivered[rec.key] = s.delivered[rec.key].withRange(rec.firstLine, rec.lastLine)
	}
	if pending.readUnit != nil {
		k := *pending.readUnit
		delete(s.inFlightReads, k)
		if delivered {
			s.emittedReads[k] = struct{}{}
		}
	}
	if pending.areaKey != nil {
		k := *pending.areaKey
		delete(s.inFlightAreas, k)
		if delivered {
			s.emittedAreas[k] = struct{}{}
		}
	}
}

// ClearSession removes all per-session and per-turn navigation state on session close.
func (s *Service) ClearSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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
	map[turnReadKey]lineSet,
	map[turnUnitKey]struct{},
	map[sessionAreaKey]struct{},
) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.advanceTurnLocked(in.SessionID, in.TurnID)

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
	return prior, reads, areas
}

func (s *Service) reserveRead(k turnUnitKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, done := s.emittedReads[k]; done {
		return false
	}
	if _, busy := s.inFlightReads[k]; busy {
		return false
	}
	s.inFlightReads[k] = struct{}{}
	return true
}

func (s *Service) reserveArea(k sessionAreaKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, done := s.emittedAreas[k]; done {
		return false
	}
	if _, busy := s.inFlightAreas[k]; busy {
		return false
	}
	s.inFlightAreas[k] = struct{}{}
	return true
}

func (s *Service) recordDeliveredReads(sessionID, turnID string, recs []deliveredReadRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.advanceTurnLocked(sessionID, turnID)
	for _, rec := range recs {
		s.delivered[rec.key] = s.delivered[rec.key].withRange(rec.firstLine, rec.lastLine)
	}
}

// advanceTurnLocked evicts completed turn state when a session advances to a new TurnID.
func (s *Service) advanceTurnLocked(sessionID, turnID string) {
	if sessionID == "" || turnID == "" {
		return
	}
	prev, ok := s.activeTurn[sessionID]
	if ok && prev != "" && prev != turnID {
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
