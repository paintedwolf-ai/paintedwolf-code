package queryengine

import (
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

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
	Position   PositionVector
	Complete   bool
	LastEvalID int64
	LastBootID string
	AnchorTime time.Time // registration or last fire, from which "elapsed" counts
	DueAt      *time.Time

	// Mode-specific committed state.
	Armed       bool
	Baseline    Baseline
	Occurrences OccurrenceProgress

	Retry         Retry
	exceededLimit string // the budget that ends the subscription
	Registering   bool   // the first evaluation runs, outside the turns
	// withdrawn is why the subscription ended while it was being registered. The
	// first evaluation still settles its state, so the end is kept apart from it.
	withdrawn TerminalReason
	Pending   PendingWork

	// Unreadable says why the stored state did not decode.
	Unreadable error
	// Undelivered holds fires that could not be offered, oldest first.
	Undelivered []DeliveryEnvelope
	// undecided says why the last look gave no answer, or is nil when it gave one.
	undecided *Undecided
}

// Baseline is the answer that a watch for changes compares the next one with.
type Baseline struct {
	Rows   RowMultiset // without key columns
	Digest [32]byte
	Keyed  KeyedMap // with key columns
}

// OccurrenceProgress is how far a watch for occurrences has read its source.
type OccurrenceProgress struct {
	Epoch            string
	ExaminedThrough  int64
	DeliveredThrough int64
	Owed             []Row // examined and not delivered
}

// dropLost gives up the occurrences that the source no longer keeps and that were
// never told, and names them. oldest is zero for a source that keeps everything.
func (p *OccurrenceProgress) dropLost(oldest int64) *OverflowNotice {
	var first, last int64
	if oldest > p.ExaminedThrough+1 {
		first, last = p.ExaminedThrough+1, oldest-1
		p.ExaminedThrough = last
	}
	var kept []Row
	for _, owed := range p.Owed {
		if owed.OccurrenceSeq >= oldest {
			kept = append(kept, owed)
			continue
		}
		if first == 0 || owed.OccurrenceSeq < first {
			first = owed.OccurrenceSeq
		}
		last = max(last, owed.OccurrenceSeq)
	}
	p.Owed = kept
	if last == 0 {
		return nil
	}
	return &OverflowNotice{Epoch: p.Epoch, GapFirstSeq: first, GapLastSeq: last, EligibleLost: "unknown"}
}

// Retry counts what went wrong since the last evaluation that succeeded.
type Retry struct {
	SQLFailures  int
	HostFailures int       // of the store or another part of the host, not of the query
	At           time.Time // no evaluation before
}

// PendingWork is what an evaluation still has to look at.
type PendingWork struct {
	Eval       bool
	DueReached bool
}

// giveBack has the next evaluation look at what one took and did not settle.
func (p *PendingWork) giveBack(taken PendingWork) {
	p.Eval, p.DueReached = true, p.DueReached || taken.DueReached
}

// startAt places a new subscription where its source stands.
func (s *Subscription) startAt(position PositionVector, mark OccurrenceWatermark) {
	s.Position = position
	if s.Analysis.Mode != sqlshape.ModeOccurrence {
		return
	}
	s.Occurrences.Epoch = mark.Epoch
	from := mark.LatestSeq
	switch s.Request.Since {
	case sqlshape.SinceRetained:
		if mark.OldestRetainedSeq > 0 {
			from = mark.OldestRetainedSeq - 1
		}
	case sqlshape.SinceOpen:
		for _, seq := range mark.OpenSeqs {
			s.Occurrences.Owed = append(s.Occurrences.Owed, Row{OccurrenceEpoch: mark.Epoch, OccurrenceSeq: seq})
		}
	case sqlshape.SinceStart:
	}
	s.Occurrences.ExaminedThrough, s.Occurrences.DeliveredThrough = from, from
}

// runnable reports work that waits only for its turn or its retry time.
func (s *Subscription) runnable() bool {
	return s.Pending.Eval && !s.Registering && s.State != StateTerminal && !s.Paused && !s.Full
}

// hasBaseline reports whether a watch for changes has an answer to compare the
// next one with. Until then its position stays where it was registered.
func (s *Subscription) hasBaseline() bool {
	return s.Analysis.Mode == sqlshape.ModeChange && s.State == StateArmed
}

// awaitsEmpty reports whether a repeating condition has told its answer and
// looks for the empty one that arms it again. A fire resets the time that
// "elapsed" counts, so the next look differs although no source moved.
func (s *Subscription) awaitsEmpty() bool {
	return s.Analysis.Mode == sqlshape.ModeSatisfied && s.Repeat && !s.Armed
}

// OccurrencesToRead returns where the next page of an occurrence source in epoch
// begins, and the earlier occurrences that are still owed.
func (s *Subscription) OccurrencesToRead(epoch string) (after int64, owed []int64) {
	if s.Occurrences.Epoch != "" && s.Occurrences.Epoch != epoch {
		return 0, nil
	}
	for _, r := range s.Occurrences.Owed {
		if r.OccurrenceSeq <= s.Occurrences.ExaminedThrough {
			owed = append(owed, r.OccurrenceSeq)
		}
	}
	return s.Occurrences.ExaminedThrough, owed
}

// leaveUndecided records that a look at all that can be read gave no answer.
func (s *Subscription) leaveUndecided(snap EvalSnapshot) {
	s.undecided = &Undecided{Incomplete: snap.Gaps}
	if s.State == StateReconciling {
		s.State = StateWaitingForCompleteness
	}
}

func (s *Subscription) takeBaseline(key []byte, snap EvalSnapshot) {
	if len(s.Analysis.KeyColumns) > 0 {
		s.Baseline.Keyed = snap.keyed
		return
	}
	s.Baseline.Rows = BuildRowMultiset(key, snap.Rows)
	s.Baseline.Digest = ResultDigest(snap.Columns, s.Baseline.Rows)
}

func (s *Subscription) updateDueTime(snap EvalSnapshot, awaited bool) {
	sinceFire := EvalSnapshot{WallClock: s.AnchorTime}
	if awaited {
		// This look read no time since the fire. The next interval counts from the
		// fire, once the condition has ended. Until then that time changes nothing.
		values := snap.ClockValues
		snap.ClockValues = nil
		for _, value := range values {
			if !value.countsFromFire() {
				snap.ClockValues = append(snap.ClockValues, value)
			} else if !s.awaitsEmpty() {
				sinceFire.ClockValues = append(sinceFire.ClockValues, value)
			}
		}
	}
	s.DueAt = nil
	for _, read := range []EvalSnapshot{snap, sinceFire} {
		if dueAt, ok := ComputeDueTime(s.Analysis.ClockComparisons, read); ok && (s.DueAt == nil || dueAt.Before(*s.DueAt)) {
			s.DueAt = &dueAt
		}
	}
}

// cloneForCandidate returns a deep copy, on which an evaluation settles before
// its answer is stored.
func (s *Subscription) cloneForCandidate() *Subscription {
	cp := *s
	cp.Position = s.Position.Clone()
	if s.Baseline.Rows != nil {
		cp.Baseline.Rows = make(RowMultiset, len(s.Baseline.Rows))
		for k, v := range s.Baseline.Rows {
			cp.Baseline.Rows[k] = v
		}
	}
	if s.Baseline.Keyed != nil {
		cp.Baseline.Keyed = make(KeyedMap, len(s.Baseline.Keyed))
		for k, v := range s.Baseline.Keyed {
			cp.Baseline.Keyed[k] = v
		}
	}
	if len(s.Occurrences.Owed) > 0 {
		cp.Occurrences.Owed = slices.Clone(s.Occurrences.Owed)
	}
	if s.DueAt != nil {
		d := *s.DueAt
		cp.DueAt = &d
	}
	return &cp
}

// applyCandidateCommit takes over the stored candidate and keeps the advances
// that arrived during its evaluation.
func (s *Subscription) applyCandidateCommit(cand *Subscription) {
	s.Route = cand.Route
	s.Analysis = cand.Analysis
	s.State = cand.State
	s.Terminal = cand.Terminal
	s.Position = cand.Position
	s.Complete = cand.Complete
	s.LastEvalID = cand.LastEvalID
	s.LastBootID = cand.LastBootID
	s.AnchorTime = cand.AnchorTime
	s.DueAt = cand.DueAt
	s.Armed = cand.Armed
	s.Baseline = cand.Baseline
	s.Occurrences = cand.Occurrences
	s.Retry = cand.Retry
	s.undecided = cand.undecided
	if cand.Pending.Eval && s.State != StateTerminal {
		s.Pending.Eval = true
	}
}

// end marks the subscription as ended and drops the working state that only its
// evaluations need.
func (s *Subscription) end(reason TerminalReason) {
	s.State, s.Terminal = StateTerminal, reason
	s.Pending.Eval = false
	s.Position = NewPositionVector()
	s.Baseline.Rows, s.Baseline.Keyed, s.Occurrences.Owed = nil, nil, nil
}
