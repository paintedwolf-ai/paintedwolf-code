package sourcenav

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/guidance"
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

// claim names what a note is about, so that the note is given once: in the
// whole session if the claim has no turn, or else to one caller in one turn.
type claim struct {
	policy    string
	sessionID string
	turnID    string
	callerID  string
	rootID    string
	viewID    string
	path      string
	revision  string
	name      string
	removed   bool
	firstLine int
	lastLine  int
}

// claimHold is a claim's state: held by the result that prepared the note, and
// given once that result was delivered with it.
type claimHold struct {
	token uint64
	given bool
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
	claim          claim
	claimToken     uint64
	deliveredReads []deliveredReadRecord
}

// HasNote reports whether a winning navigation note with a nonblank summary was
// prepared for OAR projection.
func (p PendingNote) HasNote() bool {
	return strings.TrimSpace(p.Note.Policy) != "" && strings.TrimSpace(p.Note.Summary) != ""
}

// Service selects source navigation notes. Which note a result gets follows
// from what was read and edited: sizes and counts bound the work, never elapsed time, so
// one history has one set of notes on every machine. Parsing and listing run
// without locks: a generation taken before them tells afterwards whether the
// session and turn are still the ones the note was made for.
type Service struct {
	callers    FindCallers
	mu         sync.Mutex
	nextGen    uint64
	sessionGen map[string]uint64
	turnGen    map[string]uint64
	activeTurn map[string]string
	delivered  map[turnReadKey]lineSet
	claims     map[claim]claimHold
}

// NewService constructs a Service that asks callers where an edited function is
// called.
func NewService(callers FindCallers) *Service {
	return &Service{
		callers:    callers,
		sessionGen: make(map[string]uint64),
		turnGen:    make(map[string]uint64),
		activeTurn: make(map[string]string),
		delivered:  make(map[turnReadKey]lineSet),
		claims:     make(map[claim]claimHold),
	}
}

// BeginTurn establishes authoritative turn ownership for sessionID, evicting
// any previous turn state without relying on observation order or lexical ID
// ordering. Re-entering the same active turn is idempotent.
func (s *Service) BeginTurn(sessionID, turnID string) {
	if s == nil || sessionID == "" || turnID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessionGen[sessionID]; !ok {
		s.sessionGen[sessionID] = s.nextGenerationLocked()
	}
	if prev, ok := s.activeTurn[sessionID]; ok && prev == turnID {
		return
	}
	s.turnGen[sessionID] = s.nextGenerationLocked()
	s.evictSessionTurnDataLocked(sessionID)
	s.activeTurn[sessionID] = turnID
}

// EndTurn releases authoritative turn ownership for sessionID when turnID is
// still the active turn, evicting per-turn state and advancing turnGen so
// delayed finalizations cannot mutate or resurrect closed turn state.
func (s *Service) EndTurn(sessionID, turnID string) {
	if s == nil || sessionID == "" || turnID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if active, ok := s.activeTurn[sessionID]; !ok || active != turnID {
		return
	}
	delete(s.activeTurn, sessionID)
	s.turnGen[sessionID] = s.nextGenerationLocked()
	s.evictSessionTurnDataLocked(sessionID)
}

func (s *Service) deliveredOnlyPending(in EvaluateInput, deliveredReads []deliveredReadRecord) (PendingNote, bool) {
	if len(deliveredReads) == 0 {
		return PendingNote{}, false
	}
	sessGen, tGen, _, _, ok := s.snapshotState(in)
	if !ok {
		return PendingNote{}, false
	}
	return PendingNote{
		sessionID:      in.SessionID,
		turnID:         in.TurnID,
		sessionGen:     sessGen,
		turnGen:        tGen,
		deliveredReads: deliveredReads,
	}, true
}

// Prepare evaluates the winning navigation candidate without holding the shared
// service mutex across parsing or listing a folder.
// Returns (pending, true) whenever either a winning note or delivered read
// lines require settlement via Settle after OAR evaluation and delivery.
func (s *Service) Prepare(ctx context.Context, in EvaluateInput) (PendingNote, bool) {
	if s == nil || in.Observation.Empty() {
		return PendingNote{}, false
	}
	deliveredReads := collectDeliveredReads(in)
	available := guidance.AdvisoryDeliveryMetaFromContext(ctx).Budget.RemainingFor(guidance.MaxSourceNavigationNoteBytes, true)
	if ctx.Err() != nil || available <= 0 {
		return s.deliveredOnlyPending(in, deliveredReads)
	}

	// Snapshot read/area dedup state and generations briefly; release mutex before I/O or parsing.
	// Late Prepare calls for a retired turn are fenced without disturbing current-turn state.
	sessGen, tGen, priorDelivered, claimed, ok := s.snapshotState(in)
	if !ok {
		return PendingNote{}, false
	}

	pending := PendingNote{
		sessionID:      in.SessionID,
		turnID:         in.TurnID,
		sessionGen:     sessGen,
		turnGen:        tGen,
		deliveredReads: deliveredReads,
	}

	// What an edit can break outranks where a read stands, and that outranks
	// what lies around it.
	for _, evaluate := range []func() (Note, claim, bool){
		func() (Note, claim, bool) { return s.evaluateCallers(ctx, in, available, claimed) },
		func() (Note, claim, bool) { return evaluateReadContext(ctx, in, available, priorDelivered, claimed) },
		func() (Note, claim, bool) { return evaluateAreaContext(ctx, in, available, claimed) },
	} {
		if ctx.Err() != nil {
			break
		}
		note, about, found := evaluate()
		if !found {
			continue
		}
		if token, reserved := s.reserve(sessGen, tGen, about); reserved {
			pending.Note, pending.claim, pending.claimToken = note, about, token
			return s.finalize(ctx, pending)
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

	turnGen, turnActive := s.turnGen[pending.sessionID]
	currentTurn := turnActive && turnGen == pending.turnGen
	// A claim for the session outlives the turn that made it.
	if currentTurn || pending.claim.turnID == "" {
		if hold, ok := s.claims[pending.claim]; ok && !hold.given && hold.token == pending.claimToken {
			if noteDelivered {
				s.claims[pending.claim] = claimHold{token: hold.token, given: true}
			} else {
				delete(s.claims, pending.claim)
			}
		}
	}
	if currentTurn && linesDelivered {
		for _, rec := range pending.deliveredReads {
			s.delivered[rec.key] = s.delivered[rec.key].withRange(rec.firstLine, rec.lastLine)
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
	defer s.mu.Unlock()
	delete(s.sessionGen, sessionID)
	delete(s.turnGen, sessionID)
	delete(s.activeTurn, sessionID)
	s.evictSessionTurnDataLocked(sessionID)
	for k := range s.claims {
		if k.sessionID == sessionID {
			delete(s.claims, k)
		}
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
	map[claim]struct{},
	bool,
) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if in.SessionID == "" || in.TurnID == "" {
		return 0, 0, nil, nil, false
	}
	sessGen, ok := s.sessionGen[in.SessionID]
	if !ok {
		return 0, 0, nil, nil, false
	}
	active, hasTurn := s.activeTurn[in.SessionID]
	if !hasTurn || active != in.TurnID {
		return 0, 0, nil, nil, false
	}
	tGen := s.turnGen[in.SessionID]

	prior := make(map[turnReadKey]lineSet)
	for k, v := range s.delivered {
		if k.sessionID == in.SessionID && k.turnID == in.TurnID && k.callerID == in.CallerID {
			prior[k] = append(lineSet(nil), v...)
		}
	}
	claimed := make(map[claim]struct{})
	for k := range s.claims {
		if k.sessionID == in.SessionID && (k.turnID == "" || k.turnID == in.TurnID && k.callerID == in.CallerID) {
			claimed[k] = struct{}{}
		}
	}
	return sessGen, tGen, prior, claimed, true
}

func (s *Service) reserve(sessGen, tGen uint64, about claim) (uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if current, ok := s.sessionGen[about.sessionID]; !ok || current != sessGen {
		return 0, false
	}
	if current, ok := s.turnGen[about.sessionID]; about.turnID != "" && (!ok || current != tGen) {
		return 0, false
	}
	if _, taken := s.claims[about]; taken {
		return 0, false
	}
	token := s.nextGenerationLocked()
	s.claims[about] = claimHold{token: token}
	return token, true
}

func (s *Service) evictSessionTurnDataLocked(sessionID string) {
	for k := range s.delivered {
		if k.sessionID == sessionID {
			delete(s.delivered, k)
		}
	}
	for k := range s.claims {
		if k.sessionID == sessionID && k.turnID != "" {
			delete(s.claims, k)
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

// finalize fences cancellation, session, and turn changes that raced a claim.
// Failed optional work still records the delivered source lines of a turn that
// is still active.
func (s *Service) finalize(ctx context.Context, p PendingNote) (PendingNote, bool) {
	s.mu.Lock()
	active := s.sessionGen[p.sessionID] == p.sessionGen
	turnLive := p.turnID == "" || s.turnGen[p.sessionID] == p.turnGen
	s.mu.Unlock()
	if active && turnLive && ctx.Err() == nil {
		return p, true
	}
	s.Settle(p, false, false)
	p.Note, p.claim, p.claimToken = Note{}, claim{}, 0
	return p, active && turnLive && len(p.deliveredReads) > 0
}
