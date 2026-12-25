package shell

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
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
type ConnectionState struct {
	Attachments, TempTables, Parameters bool
	// TempRows means that a temporary table holds rows taken from saved data
	// or from Functions. The script cannot make those again.
	TempRows bool
	// Functions holds the results that a new connection does not give.
	Functions []FunctionResult
}

// FunctionResult is what an argument-free SQL function returned.
type FunctionResult struct {
	Name  string
	Value int64
}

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
		p.unit = Resume{Position: p.at, Lost: s.connected.lost(ctx, &s.store, len(s.bindings) > 0)}
	}
}

// connected is what the script has left on its connection so far.
type connected struct {
	tempDefined bool
	// tempFilled names temporary tables that hold rows taken from saved data
	// or from the connection, so running their statement again gives other
	// rows. Replaced, never mutated in place, so transactions and savepoints
	// can snapshot it.
	tempFilled     map[string]bool
	changes, rowID int64
}

// noteTemp records what a completed statement left in temporary tables inside
// the active transaction. A dropped temporary table takes its entry with it.
func (c *connected) noteTemp(ctx context.Context, store *workspaceStore, p *admit.Plan) error {
	if p.Explain != 0 {
		return nil
	}
	var tempWrites []string
	for o := range p.Writes {
		if o.DB == "temp" && !store.policy.Reserved(o.Name) {
			tempWrites = append(tempWrites, admit.Fold(o.Name))
		}
	}
	if len(tempWrites) == 0 {
		return nil
	}
	if p.DDL {
		c.tempDefined = true
	}
	cur := store.tx.tempFilled
	filled := slices.ContainsFunc(hardening.ConnectionFunctions(), p.Calls)
	if !filled {
		for o := range p.Reads {
			if o.DB == "temp" {
				if cur[admit.Fold(o.Name)] {
					filled = true
					break
				}
				continue
			}
			switch store.policy.Object(o.DB, o.Name).Kind {
			case schema.Graph, schema.Record, schema.Intent:
			default:
				filled = true
			}
			if filled {
				break
			}
		}
	}
	var next map[string]bool
	clone := func() map[string]bool {
		if next == nil {
			next = maps.Clone(cur)
			if next == nil {
				next = map[string]bool{}
			}
		}
		return next
	}
	if filled {
		for _, name := range tempWrites {
			if !cur[name] {
				clone()[name] = true
			}
		}
	}
	if p.DDL && len(cur) > 0 {
		if renamed := renamedTableTarget(p.Tokens); renamed != "" {
			for _, name := range tempWrites {
				if cur[name] {
					clone()[renamed] = true
					break
				}
			}
		}
	}
	if p.DDL && (len(cur) > 0 || len(next) > 0) {
		objects, err := store.userObjects(ctx, "temp")
		if err != nil {
			return err
		}
		live := make(map[string]bool, len(objects))
		for name, kind := range objects {
			if kind != "index" {
				live[admit.Fold(name)] = true
			}
		}
		src := cur
		if next != nil {
			src = next
		}
		for name := range src {
			if !live[name] {
				delete(clone(), name)
			}
		}
	}
	if next != nil {
		store.tx.tempFilled = next
	}
	return nil
}

// renamedTableTarget returns the folded target table name for an
// ALTER TABLE ... RENAME TO <name> statement, or "" otherwise.
func renamedTableTarget(toks []string) string {
	if len(toks) < 6 || !strings.EqualFold(toks[0], "alter") || !strings.EqualFold(toks[1], "table") {
		return ""
	}
	for i := 2; i+2 < len(toks); i++ {
		if strings.EqualFold(toks[i], "rename") && strings.EqualFold(toks[i+1], "to") {
			raw := toks[i+2]
			if len(raw) >= 2 {
				switch raw[0] {
				case '"', '\'', '`':
					if raw[len(raw)-1] == raw[0] {
						raw = strings.ReplaceAll(raw[1:len(raw)-1], string([]byte{raw[0], raw[0]}), string(raw[0]))
					}
				case '[':
					if raw[len(raw)-1] == ']' {
						raw = raw[1 : len(raw)-1]
					}
				}
			}
			return admit.Fold(raw)
		}
	}
	return ""
}

// lost describes what a new connection would be without.
func (c *connected) lost(ctx context.Context, store *workspaceStore, parameters bool) ConnectionState {
	state := ConnectionState{Attachments: len(store.leases) > 1, Parameters: parameters}
	if c.tempDefined {
		var n int
		// Listing the connection's own tables cannot fail before the script
		// itself does; an unread count keeps the state named.
		err := store.c.QueryRowContext(ctx, "SELECT count(*) FROM temp.howl_objects WHERE kind<>'index'").Scan(&n)
		state.TempTables = err != nil || n > 0
		state.TempRows = len(c.tempFilled) > 0 && state.TempTables
	}
	// Filling temporary tables again changes even a result of 0.
	for _, f := range []FunctionResult{{"changes", c.changes}, {"last_insert_rowid", c.rowID}} {
		if f.Value != 0 || state.TempTables {
			state.Functions = append(state.Functions, f)
		}
	}
	return state
}

// resume reports the first statement whose effect is not saved.
func (s *session) resume(ctx context.Context) Resume {
	if s.progress.begun > 0 && len(s.result.Commits) > s.progress.commits {
		return Resume{Position: s.progress.at, Saved: true, Lost: s.connected.lost(ctx, &s.store, len(s.bindings) > 0)}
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
