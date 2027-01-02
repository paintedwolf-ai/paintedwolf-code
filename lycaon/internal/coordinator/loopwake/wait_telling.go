package loopwake

import (
	"strings"
	"sync"
)

// waitTelling is what a parked program keeps reserved until the session has the
// message with its result, or never will. A program can end after its wait did,
// so what it hands over then is released at once.
type waitTelling struct {
	sessionID string

	mu       sync.Mutex
	over     bool
	releases []func()
}

func (t *waitTelling) hold(release func()) {
	t.mu.Lock()
	if !t.over {
		t.releases = append(t.releases, release)
		t.mu.Unlock()
		return
	}
	t.mu.Unlock()
	release()
}

func (t *waitTelling) end() {
	t.mu.Lock()
	releases := t.releases
	t.over, t.releases = true, nil
	t.mu.Unlock()
	for _, release := range releases {
		release()
	}
}

// WaitTold ends what was reserved for the wait's message, which is stored now or
// never will be. A message that delivers no wait ends nothing.
func (l *WaitDeliveries) WaitTold(leaseID string) {
	if telling, held := l.tellings.LoadAndDelete(strings.TrimSpace(leaseID)); held {
		telling.(*waitTelling).end()
	}
}

func (l *WaitDeliveries) forgetTellings(sessionID string) {
	l.tellings.Range(func(leaseID, telling any) bool {
		if telling.(*waitTelling).sessionID == sessionID {
			l.WaitTold(leaseID.(string))
		}
		return true
	})
}
