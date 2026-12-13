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

// Service evaluates CT04 source navigation policies deterministically with
// bounded foreground work, per-turn read deduplication, and serialized
// per-session first-area claims.
type Service struct {
	mu           sync.Mutex
	captures     *navcapture.CaptureIndex
	manifests    ManifestProvider
	publisher    ReachPublisher
	delivered    map[turnReadKey]lineSet
	emittedReads map[turnUnitKey]struct{}
	emittedAreas map[sessionAreaKey]struct{}
}

// NewService constructs a Service bound to optional catalog captures, manifest
// provider, and progressive reach publisher (CT05).
func NewService(captures *navcapture.CaptureIndex, manifests ManifestProvider, publisher ReachPublisher) *Service {
	return &Service{
		captures:     captures,
		manifests:    manifests,
		publisher:    publisher,
		delivered:    make(map[turnReadKey]lineSet),
		emittedReads: make(map[turnUnitKey]struct{}),
		emittedAreas: make(map[sessionAreaKey]struct{}),
	}
}

// Evaluate selects at most one winning source navigation note for one
// successful tool invocation within the foreground work budget.
func (s *Service) Evaluate(ctx context.Context, in EvaluateInput) (Note, bool) {
	if s == nil || in.Observation.Empty() {
		return Note{}, false
	}
	budget := in.ForegroundBudget
	if budget <= 0 {
		budget = DefaultForegroundBudget
	}
	evalCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// Priority 1: SOURCE_WRITE_CALLS (changed callable declarations).
	if !in.DisabledPolicies[PolicyWriteCalls] && len(in.Observation.Writes) > 0 {
		if note, ok := evaluateWriteCalls(evalCtx, in, s.captures, s.manifests, s.publisher); ok {
			s.recordDeliveredReads(in)
			return note, true
		}
	}

	// Priority 2: SOURCE_READ_CONTEXT (missing enclosing name > missing boundary).
	if !in.DisabledPolicies[PolicyReadContext] && len(in.Observation.Reads) > 0 {
		s.mu.Lock()
		cand, ok := evaluateReadContext(evalCtx, in, s.delivered, s.emittedReads)
		s.recordDeliveredReadsLocked(in)
		if ok {
			s.emittedReads[cand.unitKey] = struct{}{}
			s.mu.Unlock()
			return Note{
				Policy:   PolicyReadContext,
				Variant:  cand.variant,
				Summary:  cand.summary,
				Path:     cand.path,
				DedupKey: fmt.Sprintf("%s|%s|%s|%s|%d-%d", cand.rootID, cand.viewID, cand.path, cand.revision, cand.unit.FirstLine, cand.unit.LastLine),
			}, true
		}
		s.mu.Unlock()
	} else {
		s.recordDeliveredReads(in)
	}

	// Priority 3: SOURCE_AREA_CONTEXT (first read in an authorized directory per session).
	if !in.DisabledPolicies[PolicyAreaContext] && len(in.Observation.AreaReads) > 0 {
		s.mu.Lock()
		note, areaKey, ok := evaluateAreaContext(evalCtx, in, s.emittedAreas, s.captures, s.manifests, s.publisher)
		if ok {
			s.emittedAreas[areaKey] = struct{}{}
			s.mu.Unlock()
			return note, true
		}
		s.mu.Unlock()
	}

	return Note{}, false
}

// ClearSession removes per-session and per-turn navigation state on session close.
func (s *Service) ClearSession(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.delivered {
		if k.sessionID == sessionID {
			delete(s.delivered, k)
		}
	}
	for k := range s.emittedReads {
		if k.sessionID == sessionID {
			delete(s.emittedReads, k)
		}
	}
	for k := range s.emittedAreas {
		if k.sessionID == sessionID {
			delete(s.emittedAreas, k)
		}
	}
}

func (s *Service) recordDeliveredReads(in EvaluateInput) {
	if len(in.Observation.Reads) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recordDeliveredReadsLocked(in)
}

func (s *Service) recordDeliveredReadsLocked(in EvaluateInput) {
	for _, w := range in.Observation.Reads {
		if w.Clipped || w.FirstLine < 1 || w.LastLine < w.FirstLine {
			continue
		}
		rel := filepath.ToSlash(strings.TrimSpace(w.Path))
		if rel == "" || strings.TrimSpace(w.Revision) == "" {
			continue
		}
		k := turnReadKey{
			sessionID: in.SessionID,
			turnID:    in.TurnID,
			callerID:  in.CallerID,
			rootID:    w.RootID,
			viewID:    w.ViewID,
			path:      rel,
			revision:  w.Revision,
		}
		s.delivered[k] = s.delivered[k].withRange(w.FirstLine, w.LastLine)
	}
}
