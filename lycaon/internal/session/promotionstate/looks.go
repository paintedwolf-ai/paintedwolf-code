package promotionstate

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

// Landing reads how open results land on the project's files. It writes nothing.
type Landing interface {
	// Judge says how each of the jobs' results merges now. The error is of a look
	// that was ended; a result it could not judge says so itself.
	Judge(ctx context.Context, open Open, jobIDs []string) (map[string]overlayplan.Judged, error)
	// Compose lands results one after the other, in the order of jobIDs. A result
	// that does not land is left out of what the next ones land on.
	Compose(ctx context.Context, open Open, jobIDs []string) (Composed, error)
	// Reviewed identifies the preview that a landing of the job is held to, or is empty.
	Reviewed(jobID string) string
}

// answer is how the results of a chat merge, and what that rests on.
type answer struct {
	basis  basis
	judged map[string]overlayplan.Judged
}

// lasts reports an answer that holds as long as its basis stays the same. A result
// that could not be read may be readable the next time.
func (a answer) lasts() bool {
	return a.basis.proves && !slices.ContainsFunc(slices.Collect(maps.Values(a.judged)), func(j overlayplan.Judged) bool {
		return j.Err != nil && j.Needs != overlayplan.ReasonTooManyFiles
	})
}

// look is one judgement of a chat's results. It ends when nobody waits for it.
type look struct {
	basis   basis
	end     context.CancelFunc
	waiting int
	done    chan struct{}
	judged  map[string]overlayplan.Judged
	err     error
}

// looks keeps the last answer for each chat, and runs what finds the next one.
type looks struct {
	landing   Landing
	republish func(ctx context.Context, projectID, sessionID string)

	// life ends with the engine, and looking counts what runs until then.
	life    context.Context
	end     context.CancelFunc
	looking sync.WaitGroup

	mu      sync.Mutex
	answers scopedstore.LRU[answer]
	running map[string][]*look
	// wanted are the chats whose boards wait for an answer, by what was last read
	// of them, and served those that something looks at for their board.
	wanted map[string]Open
	served map[string]bool
	closed bool
}

func newLooks() *looks {
	life, end := context.WithCancel(context.Background())
	return &looks{life: life, end: end, running: map[string][]*look{}, wanted: map[string]Open{}, served: map[string]bool{}}
}

// judge answers for the results as they are when it is asked. It keeps to the last
// answer while nothing changed, and joins a look that is under way.
func (s *looks) judge(ctx context.Context, open Open, plan overlayplan.Plan) (map[string]overlayplan.Judged, error) {
	at := basisOf(open, plan, s.landing)
	s.mu.Lock()
	if held, ok := s.answers.Load(open.SessionID); ok && held.basis == at && held.lasts() {
		s.mu.Unlock()
		return held.judged, nil
	}
	if s.closed {
		s.mu.Unlock()
		return nil, context.Canceled
	}
	running := s.running[open.SessionID]
	i := slices.IndexFunc(running, func(l *look) bool { return at.proves && l.basis == at })
	var joined *look
	if i >= 0 {
		joined = running[i]
	} else {
		joined = &look{basis: at, done: make(chan struct{})}
		var looking context.Context
		looking, joined.end = context.WithCancel(s.life)
		s.running[open.SessionID] = append(running, joined)
		s.looking.Go(func() { s.run(looking, joined, open, plan.Admitted()) })
	}
	joined.waiting++
	s.mu.Unlock()
	select {
	case <-joined.done:
		return joined.judged, joined.err
	case <-ctx.Done():
		s.mu.Lock()
		defer s.mu.Unlock()
		if joined.waiting--; joined.waiting == 0 {
			s.leave(open.SessionID, joined)
		}
		return nil, ctx.Err()
	}
}

func (s *looks) run(ctx context.Context, l *look, open Open, jobIDs []string) {
	l.judged, l.err = s.landing.Judge(ctx, open, jobIDs)
	s.mu.Lock()
	defer s.mu.Unlock()
	if l.err == nil && slices.Contains(s.running[open.SessionID], l) {
		s.answers.Store(open.SessionID, answer{l.basis, l.judged})
	}
	s.leave(open.SessionID, l)
	close(l.done)
}

// leave ends a look, so that nobody joins it. The caller holds mu.
func (s *looks) leave(sessionID string, l *look) {
	l.end()
	left := slices.DeleteFunc(slices.Clone(s.running[sessionID]), func(at *look) bool { return at == l })
	if s.running[sessionID] = left; len(left) == 0 {
		delete(s.running, sessionID)
	}
}

// published is the last answer if nothing changed since. If something did, it asks
// for a look, after which the board is published again.
func (s *looks) published(open Open, plan overlayplan.Plan) map[string]overlayplan.Judged {
	at := basisOf(open, plan, s.landing)
	s.mu.Lock()
	defer s.mu.Unlock()
	if held, ok := s.answers.Load(open.SessionID); ok && held.basis == at {
		return held.judged
	}
	if s.closed {
		return nil
	}
	s.wanted[open.SessionID] = open
	if !s.served[open.SessionID] {
		s.served[open.SessionID] = true
		s.looking.Go(func() { s.serve(open.SessionID) })
	}
	return nil
}

// serve looks at one chat until its board waits for no answer. Each chat has its
// own, so that a long look keeps no other board waiting.
func (s *looks) serve(sessionID string) {
	for {
		s.mu.Lock()
		open, waits := s.wanted[sessionID]
		delete(s.wanted, sessionID)
		if !waits || s.closed {
			delete(s.served, sessionID)
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		if _, err := s.judge(s.life, open, open.Overlaps()); err == nil {
			if s.republish != nil {
				s.republish(s.life, open.Tasks[0].ProjectID, sessionID)
			}
		} else if !errors.Is(err, context.Canceled) {
			slog.WarnContext(s.life, "look at how results merge", "session_id", sessionID, "error", err)
		}
	}
}

// forget ends the looks at a chat and drops its answer.
func (s *looks) forget(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers.Delete(sessionID)
	delete(s.wanted, sessionID)
	for _, l := range s.running[sessionID] {
		l.end()
	}
	delete(s.running, sessionID)
}

// close ends every look and waits for them.
func (s *looks) close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.end()
	s.looking.Wait()
}
