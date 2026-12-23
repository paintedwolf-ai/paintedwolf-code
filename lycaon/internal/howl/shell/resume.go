package shell

import (
	"context"
	"strings"
)

// Position is one statement of the submitted script. Text is a bounded excerpt
// on one line. Repeat counts earlier statements on the same line that read the
// same, so an excerpt always names one statement.
type Position struct {
	Text         string
	Line, Repeat int
}

// ConnectionState is what a script set on its connection. A new invocation
// starts without it.
type ConnectionState struct{ Attachments, TempTables, Parameters, InsertedRow bool }

// Resume is where a new invocation continues without skipping or repeating a
// saved write. Saved means the statement itself was committed and the next one
// is first; otherwise nothing from this statement on was saved.
type Resume struct {
	Position
	Saved bool
	Lost  ConnectionState
}

// maxExcerpt bounds a statement quoted back to its author.
const maxExcerpt = 120

func excerpt(text string) string {
	line := strings.TrimSuffix(strings.Join(strings.Fields(text), " "), ";")
	if runes := []rune(line); len(runes) > maxExcerpt {
		return string(runes[:maxExcerpt]) + "…"
	}
	return line
}

// progress tracks where the script is and its open unit: the current statement in autocommit, or the
// statement that opened the current transaction.
type progress struct {
	at      Position
	unit    Resume
	commits int
	begun   int
	lines   int
	line    int
	seen    map[string]int
}

// begin records the statement the script reached, before anything can fail.
func (s *session) begin(ctx context.Context, line int, text string) {
	p := &s.progress
	if p.line != line || p.seen == nil {
		p.line, p.seen = line, map[string]int{}
	}
	p.at = Position{Line: line, Text: excerpt(text)}
	p.at.Repeat = p.seen[p.at.Text]
	p.seen[p.at.Text]++
	p.begun++
	p.commits = len(s.result.Commits)
	if s.store.autocommit() {
		p.unit = Resume{Position: p.at, Lost: s.connectionState(ctx)}
	}
}

func (s *session) connectionState(ctx context.Context) ConnectionState {
	state := ConnectionState{Attachments: len(s.store.leases) > 1, Parameters: len(s.bindings) > 0, InsertedRow: s.rowID != 0}
	if s.tempDefined {
		var n int
		// Listing the connection's own tables cannot fail before the script
		// itself does; an unread count keeps the state named.
		err := s.store.c.QueryRowContext(ctx, "SELECT count(*) FROM temp.howl_objects WHERE kind<>'index'").Scan(&n)
		state.TempTables = err != nil || n > 0
	}
	return state
}

// resume reports the first statement whose effect is not saved.
func (s *session) resume(ctx context.Context) Resume {
	if s.progress.begun > 0 && len(s.result.Commits) > s.progress.commits {
		return Resume{Position: s.progress.at, Saved: true, Lost: s.connectionState(ctx)}
	}
	return s.progress.unit
}

// stopped describes the failure of a script. A failure of its first statement
// needs no place to continue from.
func (s *session) stopped(ctx context.Context, err error) *StatementError {
	stop := &StatementError{Index: max(1, s.statements), At: s.progress.at, Err: err}
	if resume := s.resume(context.WithoutCancel(ctx)); s.progress.begun > 1 || resume.Saved {
		stop.Resume = &resume
	}
	return stop
}
