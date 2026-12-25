package promotionstate

import (
	"context"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/overlayplan"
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

// SetLanding names what tries landings.
func (m *Service) SetLanding(landing Landing) { m.landing = landing }

// SetRepublish names what publishes a chat's board again once its results were judged.
func (m *Service) SetRepublish(publish func(ctx context.Context, projectID, sessionID string)) {
	m.republish = publish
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

// judge answers for the results as they are when it is asked. It keeps to the last
// answer while nothing changed, and joins a look that is under way.
func (m *Service) judge(ctx context.Context, open Open, plan overlayplan.Plan) (map[string]overlayplan.Judged, error) {
	at := m.basisOf(open, plan)
	m.mu.Lock()
	if held, ok := m.answers.Load(open.SessionID); ok && held.basis == at && held.lasts() {
		m.mu.Unlock()
		return held.judged, nil
	}
	if m.closed {
		m.mu.Unlock()
		return nil, context.Canceled
	}
	running := m.running[open.SessionID]
	i := slices.IndexFunc(running, func(l *look) bool { return at.proves && l.basis == at })
	var joined *look
	if i >= 0 {
		joined = running[i]
	} else {
		joined = &look{basis: at, done: make(chan struct{})}
		var looking context.Context
		looking, joined.end = context.WithCancel(m.life)
		m.running[open.SessionID] = append(running, joined)
		m.looking.Go(func() { m.run(looking, joined, open, plan.Admitted()) })
	}
	joined.waiting++
	m.mu.Unlock()
	select {
	case <-joined.done:
		return joined.judged, joined.err
	case <-ctx.Done():
		m.mu.Lock()
		defer m.mu.Unlock()
		if joined.waiting--; joined.waiting == 0 {
			m.leave(open.SessionID, joined)
		}
		return nil, ctx.Err()
	}
}

func (m *Service) run(ctx context.Context, l *look, open Open, jobIDs []string) {
	l.judged, l.err = m.landing.Judge(ctx, open, jobIDs)
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.err == nil && slices.Contains(m.running[open.SessionID], l) {
		m.answers.Store(open.SessionID, answer{l.basis, l.judged})
	}
	m.leave(open.SessionID, l)
	close(l.done)
}

// leave ends a look, so that nobody joins it. The caller holds mu.
func (m *Service) leave(sessionID string, l *look) {
	l.end()
	left := slices.DeleteFunc(slices.Clone(m.running[sessionID]), func(at *look) bool { return at == l })
	if m.running[sessionID] = left; len(left) == 0 {
		delete(m.running, sessionID)
	}
}

// published is the last answer if nothing changed since. If something did, it asks
// for a look, after which the board is published again.
func (m *Service) published(open Open, plan overlayplan.Plan) (map[string]overlayplan.Judged, bool) {
	at := m.basisOf(open, plan)
	m.mu.Lock()
	defer m.mu.Unlock()
	if held, ok := m.answers.Load(open.SessionID); ok && held.basis == at {
		return held.judged, true
	}
	if m.closed {
		return nil, false
	}
	if _, waits := m.wanted[open.SessionID]; !waits {
		m.queue = append(m.queue, open.SessionID)
	}
	m.wanted[open.SessionID] = open
	if !m.working {
		m.working = true
		m.looking.Go(m.work)
	}
	return nil, false
}

// work looks at the chats whose boards wait for an answer, one after the other.
func (m *Service) work() {
	for {
		m.mu.Lock()
		if len(m.queue) == 0 || m.closed {
			m.working = false
			m.mu.Unlock()
			return
		}
		sessionID := m.queue[0]
		open, waits := m.wanted[sessionID]
		m.queue = m.queue[1:]
		delete(m.wanted, sessionID)
		m.mu.Unlock()
		if !waits {
			continue
		}
		if _, err := m.judge(m.life, open, overlayplan.Build(sessionID, open.Tasks, open.sources())); err == nil && m.republish != nil {
			m.republish(m.life, open.Tasks[0].ProjectID, sessionID)
		}
	}
}

// Forget ends the looks at a chat and drops what is known of its results.
func (m *Service) Forget(sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storedPaths.Delete(sessionID)
	m.answers.Delete(sessionID)
	delete(m.wanted, sessionID)
	for _, l := range m.running[sessionID] {
		l.end()
	}
	delete(m.running, sessionID)
}

// Close ends every look and waits for them.
func (m *Service) Close() {
	m.mu.Lock()
	m.closed = true
	m.mu.Unlock()
	m.end()
	m.looking.Wait()
}
