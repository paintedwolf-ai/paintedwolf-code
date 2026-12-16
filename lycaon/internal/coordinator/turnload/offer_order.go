package turnload

import (
	"slices"
	"sort"
	"strings"
)

// OfferOrder orders the tools a request offers beyond its floor and records
// the result as the session's offer order. Tools already offered keep their
// order and newly offered tools follow by name, so while tools only join, each
// request's tools extend the previous request's and its cached tools prefix.
func (l *Ledger) OfferOrder(sessionID string, joined []string) []string {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return sortedNames(joined)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.session(sessionID)
	s.offered = extendOrder(s.offered, joined)
	return slices.Clone(s.offered)
}

// extendOrder keeps the names of prior that remain in present in their prior
// order and appends the rest of present by name.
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
	return append(out, sortedKeys(want)...)
}

func sortedNames(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)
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
