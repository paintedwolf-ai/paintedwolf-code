package toolvocabtest

import "strings"

// RosterRowClaim is one roster row and the indented lines under it, which
// describe the named agent rather than the text's reader.
type RosterRowClaim struct {
	AgentID string
	// Row is the roster line itself; Under is the indented lines below it.
	Row, Under string
}

// RosterClaims is a text split into the reader's own claims and its roster rows.
type RosterClaims struct {
	// Own is the text with every agent row's indented lines removed.
	Own  string
	Rows []RosterRowClaim
}

// SplitRosterClaims attributes the indented lines under a roster row
// "- **`id`** …" naming an agent in agents to that agent; everything else,
// including the row itself, stays the reader's own text.
func SplitRosterClaims(text string, agents map[string]bool) RosterClaims {
	var out RosterClaims
	var own, under []string
	current := -1
	flush := func() {
		if current >= 0 {
			out.Rows[current].Under = strings.Join(under, "\n")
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
			out.Rows = append(out.Rows, RosterRowClaim{AgentID: id, Row: line})
			current = len(out.Rows) - 1
		}
	}
	flush()
	out.Own = strings.Join(own, "\n")
	return out
}
