package turnload

import (
	"slices"
	"sort"
	"strings"
)

// OfferOrder orders the tools a request offers and records the result as the
// session's offer order. Tools already offered keep their relative order across
// floor/joined membership changes, and newly offered tools append in present's
// deterministic order.
func (l *Ledger) OfferOrder(sessionID string, present []string) []string {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return dedupOrder(present)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	if s.restoreOrderPending {
		// Restore seeds s.offered with persisted standing (joined) tools only;
		// prepend the session's initial floor tools ahead of restored joined tools
		// so the restored order matches the pre-restart cached tool prefix.
		seen := make(map[string]bool, len(s.offered))
		for _, name := range s.offered {
			seen[name] = true
		}
		var floorPrefix []string
		for _, name := range present {
			name = strings.TrimSpace(name)
			if name == "" || seen[name] {
				continue
			}
			if _, isStanding := s.standing[name]; !isStanding {
				seen[name] = true
				floorPrefix = append(floorPrefix, name)
			}
		}
		if len(floorPrefix) > 0 {
			s.offered = append(floorPrefix, s.offered...)
		}
		s.restoreOrderPending = false
	}
	s.offered = extendOrder(s.offered, present)
	return slices.Clone(s.offered)
}

// extendOrder keeps the names of prior that remain in present in their prior
// relative order and appends the remaining names in present's order.
func extendOrder(prior, present []string) []string {
	want := make(map[string]bool, len(present))
	for _, name := range present {
		want[name] = true
	}
	out := make([]string, 0, len(present))
	for _, name := range prior {
		if want[name] {
			out = append(out, name)
			delete(want, name)
		}
	}
	for _, name := range present {
		if want[name] {
			out = append(out, name)
			delete(want, name)
		}
	}
	return out
}

func dedupOrder(names []string) []string {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// sortByOffer orders tools by their position in offered, then the tools never
// offered by name.
func sortByOffer(tools []Load, offered []string) {
	rank := make(map[string]int, len(offered))
	for i, name := range offered {
		rank[name] = i
	}
	sort.Slice(tools, func(i, j int) bool {
		ri, iOffered := rank[tools[i].Tool]
		rj, jOffered := rank[tools[j].Tool]
		if iOffered != jOffered {
			return iOffered
		}
		if iOffered {
			return ri < rj
		}
		return tools[i].Tool < tools[j].Tool
	})
}
