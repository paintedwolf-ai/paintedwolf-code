package promptrender

import (
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentdef"
)

type rosterRowClaim struct {
	agentID string
	// row is the roster line itself; under is the indented lines below it.
	row, under string
}

type rosterClaims struct {
	// own is the text with every agent row's indented lines removed.
	own  string
	rows []rosterRowClaim
}

// splitRosterClaims attributes the indented lines under a roster row
// "- **`id`** …" naming an agent in agents to that agent; everything else,
// including the row itself, stays the reader's own text.
func splitRosterClaims(text string, agents map[string]bool) rosterClaims {
	var out rosterClaims
	var own, under []string
	current := -1
	flush := func() {
		if current >= 0 {
			out.rows[current].under = strings.Join(under, "\n")
		}
		current, under = -1, nil
	}
	for _, line := range strings.Split(text, "\n") {
		if current >= 0 && strings.HasPrefix(line, "  ") && strings.TrimSpace(line) != "" {
			under = append(under, line)
			continue
		}
		flush()
		own = append(own, line)
		rest, ok := strings.CutPrefix(line, "- **`")
		if !ok {
			continue
		}
		if id, _, ok := strings.Cut(rest, "`**"); ok && agents[id] {
			out.rows = append(out.rows, rosterRowClaim{agentID: id, row: line})
			current = len(out.rows) - 1
		}
	}
	flush()
	out.own = strings.Join(own, "\n")
	return out
}

var stockAgentIDsByRevision sync.Map

// stockAgentIDs is the set of agent ids in the stock catalog.
func stockAgentIDs(s *Stock) map[string]bool {
	if s == nil || s.Catalog == nil {
		return nil
	}
	if ids, ok := stockAgentIDsByRevision.Load(s.Catalog.Revision); ok {
		return ids.(map[string]bool)
	}
	agents, err := agentdef.LoadEffectiveWithCatalog(s.Catalog)
	if err != nil {
		return nil
	}
	ids := make(map[string]bool, len(agents))
	for _, a := range agents {
		ids[a.ID] = true
	}
	stockAgentIDsByRevision.Store(s.Catalog.Revision, ids)
	return ids
}
