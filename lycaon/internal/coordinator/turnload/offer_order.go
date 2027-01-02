package turnload

import (
	"slices"
	"sort"
	"strings"
)

// OfferOrder orders the tools a request would offer. Tools already offered keep
// their relative order across floor/joined membership changes, and newly offered
// tools append in present's deterministic order. It records nothing: a plan that
// is only projected must not move the tools of the next request.
func (l *Ledger) OfferOrder(sessionID string, present []string) []string {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return dedupOrder(present)
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	s := l.sessions[strings.TrimSpace(sessionID)]
	if s == nil {
		return dedupOrder(present)
	}
	return extendOrder(s.offered, present)
}

// RecordOffered stores the tools of a request as the session's offer order.
func (l *Ledger) RecordOffered(sessionID string, offered []string) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.session(sessionID).offered = slices.Clone(offered)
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
