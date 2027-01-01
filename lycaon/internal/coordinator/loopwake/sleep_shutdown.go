package loopwake

import (
	"context"
	"sync"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

// sessionSleeps maps a session ID to its *sessionSleep.
type sessionSleeps struct {
	sync.Map
	mu sync.Mutex
}

// state returns the session's sleep state, creating it on first use.
func (s *sessionSleeps) state(sessionID string) *sessionSleep {
	if v, ok := s.Load(sessionID); ok {
		if st, ok := v.(*sessionSleep); ok && st != nil {
			return st
		}
	}
	st := &sessionSleep{}
	actual, _ := s.LoadOrStore(sessionID, st)
	if existing, ok := actual.(*sessionSleep); ok && existing != nil {
		return existing
	}
	return st
}

func (s *sessionSleeps) activeConditions(sessionID string) []awaitstore.Condition {
	st := s.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return cloneConditions(st.conditions)
}

// stopTimers disarms every armed wait timer.
func (s *sessionSleeps) stopTimers() {
	s.Range(func(_, value any) bool {
		if st, ok := value.(*sessionSleep); ok && st != nil {
			st.mu.Lock()
			cancelSleepTimerLocked(st)
			st.mu.Unlock()
		}
		return true
	})
}

// WaitSleepTimers joins admitted wait publication, timer delivery and condition probes.
func (l *Waits) WaitSleepTimers(ctx context.Context) error {
	if l == nil {
		return nil
	}
	return l.timerWork.Wait(ctx)
}
