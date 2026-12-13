package turnload

import (
	"sort"
	"strings"
)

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
		if _, exists := s.standing[name]; !exists {
			s.standing[name] = Load{Tool: name, Source: SourceFallback, Turn: s.openingMessageID}
		}
	}
}

// ReconcileCatalog applies current permission filtering before a continuation.
func (l *Ledger) ReconcileCatalog(sessionID string, loadable []string, failure RankingFailure) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.loadable = make(map[string]bool, len(loadable))
	for _, name := range loadable {
		if name = strings.TrimSpace(name); name != "" {
			s.loadable[name] = true
		}
	}
	s.loadableKnown = true
	for name := range s.deferredSpeculative {
		if !s.loadable[name] {
			delete(s.deferredSpeculative, name)
		}
	}
	for name := range s.requested {
		if !s.loadable[name] {
			delete(s.requested, name)
		}
	}
	changed := false
	var removed []string
	for name := range s.standing {
		if !s.loadable[name] {
			changed = true
			delete(s.standing, name)
			removed = append(removed, name)
		}
	}
	if len(removed) > 0 {
		sort.Strings(removed)
		s.mandatoryWithdrawals++
		s.appendChange(StandingChangeEvent{
			Kind:   StandingChangeMandatoryWithdrawal,
			Turn:   s.openingMessageID,
			Tools:  removed,
			Reason: string(WithdrawalPolicyRevocation),
		})
	}
	wasFull, count := s.fullCatalog, len(s.standing)
	if s.fullCatalog || failure.RequiresFullCatalog() {
		s.exposeCatalog()
	}
	return changed || wasFull != s.fullCatalog || count != len(s.standing)
}
