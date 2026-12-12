package turnload

import "strings"

// FullCatalog reports whether selection has yielded to complete visibility.
func (l *Ledger) FullCatalog(sessionID string) bool {
	if l == nil {
		return false
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	return s != nil && s.fullCatalog
}

// ExposeCatalog expands the current permitted set without inventing requests.
func (l *Ledger) ExposeCatalog(sessionID string, failure RankingFailure) {
	if l == nil || strings.TrimSpace(sessionID) == "" || !failure.RequiresFullCatalog() {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.session(sessionID).exposeCatalog()
}

func (s *sessionLoads) exposeCatalog() {
	s.fullCatalog = true
	for name := range s.loadable {
		if !s.authorized[name] {
			continue
		}
		if _, exists := s.standing[name]; !exists {
			s.standing[name] = Load{Tool: name, Source: SourceFallback, Turn: s.openingMessageID, Identity: s.identities[name]}
		}
	}
}

func (s *sessionLoads) activeSet() map[string]bool {
	out := make(map[string]bool, len(s.standing))
	for name, load := range s.standing {
		if s.surfaceKnown {
			if !s.loadable[name] || !s.authorized[name] || !identityMatches(load, s.identities[name]) {
				continue
			}
		}
		out[name] = true
	}
	return out
}

// ReconcileCatalog applies current permission filtering and surface visibility
// before a continuation, preserving standing requests across temporary floor
// promotions or hidden surfaces while pruning revoked or mismatched tools.
func (l *Ledger) ReconcileCatalog(sessionID string, surface Surface, failure RankingFailure) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	prevActive := s.activeSet()
	visibilityChanged := s.applySurface(surface)
	changed := false
	for name, load := range s.standing {
		if !s.retainLoad(name, load, true) {
			changed = true
			delete(s.standing, name)
		}
	}
	wasFull, count := s.fullCatalog, len(s.standing)
	if s.fullCatalog || failure.RequiresFullCatalog() {
		s.exposeCatalog()
	}
	nextActive := s.activeSet()
	return changed || visibilityChanged || !sameBoolSet(prevActive, nextActive) || wasFull != s.fullCatalog || count != len(s.standing)
}
