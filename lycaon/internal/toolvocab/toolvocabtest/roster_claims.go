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
	first := -1
	flush := func() {
		if first >= 0 {
			for i := first; i < len(out.Rows); i++ {
				out.Rows[i].Under = strings.Join(under, "\n")
			}
		}
		first, under = -1, nil
	}
	for _, line := range strings.Split(text, "\n") {
		if first >= 0 && strings.HasPrefix(line, "  ") && strings.TrimSpace(line) != "" {
			under = append(under, line)
			continue
		}
		flush()
		own = append(own, line)
		start := len(out.Rows)
		rest, more := strings.CutPrefix(line, "- **`")
		for more {
			id, after, ok := strings.Cut(rest, "`**")
			if !ok || !agents[id] {
				break
			}
			out.Rows = append(out.Rows, RosterRowClaim{AgentID: id, Row: line})
			rest, more = strings.CutPrefix(after, ", **`")
		}
		if len(out.Rows) > start {
			first = start
		}
	}
	flush()
	out.Own = strings.Join(own, "\n")
	return out
}
