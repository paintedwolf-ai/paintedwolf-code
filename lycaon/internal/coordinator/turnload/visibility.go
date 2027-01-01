package turnload

import (
	"sort"
	"strings"
)

// Surface describes the policy-filtered tool visibility compiled for one turn
// opening or continuation.
type Surface struct {
	// Immediate names the policy-filtered tools on this turn's floor.
	Immediate []string
	// Loadable names the policy-filtered deferred tools requestable on this turn.
	Loadable []string
	// Authorized names every tool currently permitted by session policy,
	// including tools temporarily absent from this presentation surface.
	// When empty, Immediate union Loadable is treated as the authorized set.
	Authorized []string
	// Identities maps tool names to their current catalog binding identity
	// (empty for native tools, "mcp:<source_id>" for MCP tools).
	Identities map[string]string
}

func (s *sessionLoads) applySurface(surface Surface) (visibilityChanged bool) {
	immediate := make(map[string]bool, len(surface.Immediate))
	for _, name := range surface.Immediate {
		if name = strings.TrimSpace(name); name != "" {
			immediate[name] = true
		}
	}
	loadable := make(map[string]bool, len(surface.Loadable))
	for _, name := range surface.Loadable {
		if name = strings.TrimSpace(name); name != "" && !immediate[name] {
			loadable[name] = true
		}
	}
	authorized := make(map[string]bool, len(surface.Authorized)+len(immediate)+len(loadable))
	if len(surface.Authorized) > 0 {
		for _, name := range surface.Authorized {
			if name = strings.TrimSpace(name); name != "" {
				authorized[name] = true
			}
		}
	} else {
		for name := range immediate {
			authorized[name] = true
		}
		for name := range loadable {
			authorized[name] = true
		}
	}
	identities := make(map[string]string, len(surface.Identities))
	for name, id := range surface.Identities {
		if name = strings.TrimSpace(name); name != "" {
			identities[name] = strings.TrimSpace(id)
		}
	}
	for name := range loadable {
		if !authorized[name] {
			delete(loadable, name)
		}
	}
	// A replacement binding cannot inherit a request. A surface that stops
	// offering a tool leaves the need on record.
	for name := range s.requested {
		prior, bound := s.identities[name]
		if current, ok := identities[name]; bound && ok && prior != current {
			delete(s.requested, name)
		}
	}
	visibilityChanged = s.surfaceKnown && (!sameBoolSet(s.immediate, immediate) || !sameBoolSet(s.loadable, loadable))
	s.surfaceKnown = true
	s.restored = false
	s.immediate = immediate
	s.loadable = loadable
	s.authorized = authorized
	s.identities = identities
	return visibilityChanged
}

func sameBoolSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func identityMatches(load Load, currentID string) bool {
	return strings.TrimSpace(load.Identity) == strings.TrimSpace(currentID)
}

func (s *sessionLoads) retainLoad(name string, load Load, keepNonRequested bool) bool {
	if !s.authorized[name] || !identityMatches(load, s.identities[name]) {
		return false
	}
	if load.Source == SourceRequested {
		return true
	}
	return keepNonRequested && s.loadable[name]
}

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
	joining := s.nextJoining(false)
	for name := range s.loadable {
		if !s.authorized[name] {
			continue
		}
		if _, exists := s.standing[name]; !exists {
			s.standing[name] = Load{Tool: name, Source: SourceFallback, Turn: s.openingMessageID, Identity: s.identities[name], Joined: joining}
		}
	}
}

func (s *sessionLoads) activeSet() map[string]bool {
	if s.restored && !s.surfaceKnown {
		return map[string]bool{}
	}
	out := make(map[string]bool, len(s.standing))
	for name, load := range s.standing {
		if s.surfaceKnown && !s.presents(name, load) {
			continue
		}
		out[name] = true
	}
	return out
}

// presents reports whether the current surface offers a standing load. Closed
// steps keep offering a loaded connected tool, which no step lists by name.
func (s *sessionLoads) presents(name string, load Load) bool {
	return s.accepts(name) && identityMatches(load, s.identities[name])
}

// accepts reports whether a load of name would join the current surface.
func (s *sessionLoads) accepts(name string) bool {
	return s.authorized[name] && (s.loadable[name] || s.identities[name] != "" && !s.immediate[name])
}

// Present sets what the request about to be built offers and can load. Loads
// that it does not present keep standing for a later request.
func (l *Ledger) Present(sessionID string, surface Surface) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.applySurface(surface)
	if s.fullCatalog {
		s.exposeCatalog()
	}
}

// ReconcileCatalog applies current permission filtering and surface visibility
// before a continuation, preserving standing requests across temporary floor
// promotions or hidden surfaces while pruning revoked or mismatched tools.
func (l *Ledger) ReconcileCatalog(sessionID, openingMessageID string, surface Surface, failure RankingFailure) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.openingMessageID = strings.TrimSpace(openingMessageID)
	wasRestored := s.restored && !s.surfaceKnown
	prevActive := s.activeSet()
	visibilityChanged := s.applySurface(surface)
	changed := false
	// Permission filtering drops the needs of tools the session may no longer use.
	for name := range s.requested {
		if !s.authorized[name] {
			delete(s.requested, name)
		}
	}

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
	restoredMovedToFloor := wasRestored && len(s.standing) > 0 && len(nextActive) < len(s.standing)
	return changed || visibilityChanged || restoredMovedToFloor || !sameBoolSet(prevActive, nextActive) || wasFull != s.fullCatalog || count != len(s.standing)
}

// Withdraw removes only the bindings observed during the policy check.
func (l *Ledger) Withdraw(sessionID string, stale []Load) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil {
		return nil
	}
	var removed []string
	for _, load := range stale {
		name := load.Tool
		if current, ok := s.standing[name]; !ok || !identityMatches(current, load.Identity) {
			continue
		}
		delete(s.standing, name)
		delete(s.requested, name)
		delete(s.loadable, name)
		delete(s.authorized, name)
		removed = append(removed, name)
	}
	sort.Strings(removed)
	return removed
}
