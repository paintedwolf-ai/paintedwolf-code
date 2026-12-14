package policyfacts

import (
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
)

const (
	maxOptionalReadNotices = 512
	optionalReadNoticeCode = "OPTIONAL_PROTECTED_READ_WITHHELD"
)

type optionalReadNotices struct {
	mu    sync.Mutex
	shown map[string]map[string]struct{}
}

// ForgetSession releases a chat's optional read and source navigation observations.
func (m *Service) ForgetSession(sessionID string) {
	m.optionalReads.mu.Lock()
	delete(m.optionalReads.shown, sessionID)
	m.optionalReads.mu.Unlock()
	if m.sourceNav != nil {
		m.sourceNav.ClearSession(sessionID)
	}
}

func (n *optionalReadNotices) observe(sessionID string, facts guidance.ToolResultFacts) ([]string, bool) {
	observation := facts.Confine
	if sessionID == "" || !facts.Succeeded() || !facts.CommandExitedZero || observation.Running ||
		len(observation.FailedStages) != 0 || observation.Destination != "" || len(observation.Refusals.Refusals) == 0 {
		return nil, true
	}
	for _, refusal := range observation.Refusals.Refusals {
		if refusal.Recovery != confine.RecoverReadPath || refusal.Target == "" {
			return nil, true
		}
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.shown == nil {
		n.shown = make(map[string]map[string]struct{})
	}
	seen := n.shown[sessionID]
	if seen == nil {
		seen = make(map[string]struct{})
		n.shown[sessionID] = seen
	}
	var paths []string
	complete := true
	for _, refusal := range observation.Refusals.Refusals {
		if _, exists := seen[refusal.Target]; exists {
			continue
		}
		if len(seen) >= maxOptionalReadNotices || len(paths) >= guidance.MaxAdvisoryProducerListItems {
			complete = false
			break
		}
		seen[refusal.Target] = struct{}{}
		paths = append(paths, refusal.Target)
	}
	return paths, complete
}

func (n *optionalReadNotices) release(sessionID string, paths []string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	seen := n.shown[sessionID]
	for _, path := range paths {
		delete(seen, path)
	}
	if len(seen) == 0 {
		delete(n.shown, sessionID)
	}
}
