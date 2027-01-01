package assembly

import (
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

// skillSelection names the guidance the host gave a turn: a skill's procedure,
// or the line that names the skill.
type skillSelection struct {
	turn, skill string
	procedure   bool
}

// skillRow is skill guidance that stands in a session's history.
type skillRow struct {
	skillSelection
	message api.Message
	// after is the message the row follows.
	after string
	// atOpening marks a row that follows the request instead of tool results.
	atOpening bool
	// body is the procedure's text; empty for a line that names a skill.
	body string
	// procedureID names the standing procedure this row refers to.
	procedureID string
}

// deliveredRows are the rows the host placed between a session's messages.
// A row keeps the text and the place of its first request, whatever step or
// turn follows, so the history a provider cached only grows. They live as long
// as the process.
type deliveredRows struct {
	mu     sync.Mutex
	briefs map[string]string
	skills []skillRow
	placed int
}

func (c *SessionPromptCache) deliveredTo(sessionID string) *deliveredRows {
	if c == nil {
		return &deliveredRows{}
	}
	c.deliveredMu.Lock()
	defer c.deliveredMu.Unlock()
	if rows, ok := c.delivered.Load(sessionID); ok && rows != nil {
		return rows
	}
	rows := &deliveredRows{}
	c.delivered.Store(sessionID, rows)
	return rows
}

// projection returns a cache that reads what the session was given and keeps
// nothing a projection adds.
func (c *SessionPromptCache) projection(sessionID string) *SessionPromptCache {
	from := c.deliveredTo(sessionID)
	from.mu.Lock()
	defer from.mu.Unlock()
	rows := &deliveredRows{briefs: map[string]string{}, skills: slices.Clone(from.skills), placed: from.placed}
	for id, text := range from.briefs {
		rows.briefs[id] = text
	}
	out := &SessionPromptCache{}
	out.delivered.Store(sessionID, rows)
	return out
}

// brief returns the text the session was given before message id, rendering it
// on the first request.
func (d *deliveredRows) brief(id string, render func() string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if text, ok := d.briefs[id]; ok {
		return text
	}
	text := render()
	if text == "" {
		return ""
	}
	if d.briefs == nil {
		d.briefs = map[string]string{}
	}
	d.briefs[id] = text
	return text
}

// standing returns the position of a selection's row, or -1.
func (d *deliveredRows) standing(selection skillSelection) int {
	return slices.IndexFunc(d.skills, func(r skillRow) bool { return r.skillSelection == selection })
}

// place adds a row, or moves the selection's row whose message left history.
func (d *deliveredRows) place(row skillRow) {
	if at := d.standing(row.skillSelection); at >= 0 {
		row.message.ID = d.skills[at].message.ID
		d.skills[at] = row
		return
	}
	d.placed++
	row.message.ID = fmt.Sprintf("%s-%d", row.message.ID, d.placed)
	d.skills = append(d.skills, row)
}

// visible returns the rows whose message, and whose procedure, messages hold.
func (d *deliveredRows) visible(messages []api.Message) map[string][]skillRow {
	next := make(map[string]int, len(messages))
	for i, m := range messages {
		if m.ID != "" {
			next[m.ID] = i + 1
		}
	}
	out := map[string][]skillRow{}
	shown := map[string]bool{}
	for _, row := range d.skills {
		at, ok := next[row.after]
		if !ok || (row.procedureID != "" && !shown[row.procedureID]) {
			continue
		}
		if row.atOpening && at < len(messages) && isCompactedOrOmittedTurnBoundary(messages[at]) {
			continue
		}
		shown[row.message.ID] = true
		out[row.after] = append(out[row.after], row)
	}
	return out
}
