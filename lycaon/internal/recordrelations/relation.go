package recordrelations

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

type statementScopeKey struct{}

// StatementScope identifies one SQL statement execution so record readers can
// share bounded per-statement state (never across reused caller contexts) and
// report scoped truncation or incompleteness back to the SQL shell.
type StatementScope struct {
	mu         sync.Mutex
	incomplete string
}

// WithStatementScope attaches a fresh StatementScope to ctx for one statement.
func WithStatementScope(ctx context.Context) (context.Context, *StatementScope) {
	s := &StatementScope{}
	return context.WithValue(ctx, statementScopeKey{}, s), s
}

// StatementScopeFrom returns the active SQL StatementScope, or nil outside a statement.
func StatementScopeFrom(ctx context.Context) *StatementScope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(statementScopeKey{}).(*StatementScope)
	return s
}

// MarkIncomplete records a scoped incompleteness reason on the current statement.
func (s *StatementScope) MarkIncomplete(reason string) {
	if s == nil || reason == "" {
		return
	}
	s.mu.Lock()
	if s.incomplete == "" {
		s.incomplete = reason
	}
	s.mu.Unlock()
}

// IncompleteReason returns the first scoped incompleteness reason recorded on s.
func (s *StatementScope) IncompleteReason() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.incomplete
}

// Relation is the compiled form of one catalog entry and its DDL columns.
type Relation struct {
	Name                Name
	Database            Database
	Kind                Kind
	Owner               string
	ExecutionCapability ExecutionCapability
	Evidence            Evidence
	Untrusted           []string
	Persistable         bool
	Completeness        Completeness
	Requires            []Require
	// Columns are the visible DDL columns in order; Arguments are the hidden
	// columns that carry table-valued arguments, after them.
	Columns   []string
	Arguments []string
	// Watch carries compiled watchability metadata when declared in the catalog.
	Watch *Watch
}

// All returns a copy of every compiled relation in name order.
func All() []Relation {
	out := make([]Relation, len(compiled))
	copy(out, compiled)
	return out
}

// ValidOwner reports whether owner is declared by at least one compiled relation.
func ValidOwner(owner string) bool {
	for _, r := range All() {
		if r.Owner == owner {
			return true
		}
	}
	return false
}

// Lookup returns the compiled relation with this name.
func Lookup(name string) (Relation, bool) {
	for _, r := range compiled {
		if string(r.Name) == name {
			return r, true
		}
	}
	return Relation{}, false
}

// Request carries the equality constraints SQLite pushed to a read, keyed by
// column or argument name. Values are SQLite values (string, int64, float64,
// []byte or nil).
type Request struct {
	Equal map[string]any
}

// FilterRequiredError reports a read without a value it requires. Column is a
// required column or table-valued argument.
type FilterRequiredError struct {
	Relation Name
	Column   string
}

func (e *FilterRequiredError) Error() string {
	return fmt.Sprintf("record relation %s requires %s", e.Relation, e.Column)
}

// ErrNoReader reports a relation whose reader is not bound in this session.
var ErrNoReader = errors.New("record relation has no reader")

// CodedError is implemented by domain-typed reader failures (such as
// SCAN_COMPARE_*, SCAN_PASS_NOT_FOUND, SCAN_NOT_FOUND, SCAN_NOT_COMPLETE,
// SCAN_ACCOUNTING_NOT_IN_WORKFLOW) that surface through the command database
// stop channel with their typed code and facts.
type CodedError interface {
	error
	RejectCode() string
	RejectData() map[string]any
}

// Example is a query of the right shape for a relation that requires a value:
// each required value comes from the newest row of its declared source.
// Names are catalog identifiers, never model text.
func (r Relation) Example() string {
	if len(r.Requires) == 0 {
		return ""
	}
	type group struct {
		source  Name
		order   string
		columns []string
		as      []string
	}
	var groups []*group
	pin := make([]string, 0, len(r.Requires))
	for _, q := range r.Requires {
		var g *group
		for _, candidate := range groups {
			if candidate.source == q.From.Relation && candidate.order == q.From.Order {
				g = candidate
			}
		}
		if g == nil {
			g = &group{source: q.From.Relation, order: q.From.Order}
			groups = append(groups, g)
		}
		alias := fmt.Sprintf("v%d", len(pin))
		g.columns = append(g.columns, q.From.Column)
		g.as = append(g.as, alias)
		pin = append(pin, fmt.Sprintf("r.%s = s%d.%s", q.Column, slicesIndex(groups, g), alias))
	}
	var b strings.Builder
	b.WriteString("SELECT r.* FROM ")
	for i, g := range groups {
		selected := make([]string, len(g.columns))
		present := make([]string, len(g.columns))
		for j, c := range g.columns {
			selected[j] = c + " AS " + g.as[j]
			present[j] = c + " IS NOT NULL"
		}
		fmt.Fprintf(&b, "(SELECT %s FROM %s WHERE %s ORDER BY %s DESC LIMIT 1) AS s%d CROSS JOIN ",
			strings.Join(selected, ", "), g.source, strings.Join(present, " AND "), g.order, i)
	}
	fmt.Fprintf(&b, "%s AS r WHERE %s LIMIT 20", r.Name, strings.Join(pin, " AND "))
	return b.String()
}

func slicesIndex[T comparable](list []T, v T) int {
	for i, x := range list {
		if x == v {
			return i
		}
	}
	return -1
}

// ReadRow carries one row's visible column values alongside its per-row
// untrusted flag.
type ReadRow struct {
	Values    []any
	Untrusted bool
}

// read dispatches one statement read to a bound reader.
type reader func(context.Context, Request) ([]ReadRow, error)

// Serves reports whether a reader is bound for a relation.
func (r *Readers) Serves(name Name) bool { return r != nil && r.reader(name) != nil }

// ReadRows calls the reader bound for a relation once and returns its rows
// with per-row untrusted flags in visible column order.
func (r *Readers) ReadRows(ctx context.Context, name Name, req Request) ([]ReadRow, error) {
	if r == nil {
		return nil, ErrNoReader
	}
	read := r.reader(name)
	if read == nil {
		return nil, ErrNoReader
	}
	return read(ctx, req)
}

// Read calls the reader bound for a relation once and returns its rows as
// SQLite values in visible column order.
func (r *Readers) Read(ctx context.Context, name Name, req Request) ([][]any, error) {
	rows, err := r.ReadRows(ctx, name, req)
	if err != nil {
		return nil, err
	}
	out := make([][]any, len(rows))
	for i, row := range rows {
		out[i] = row.Values
	}
	return out, nil
}

func text(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}

func integer(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

type row interface {
	values() []any
}

type untrustedRow interface {
	isUntrusted() bool
}

func adapt[T row](read func(context.Context, Request) ([]T, error)) reader {
	if read == nil {
		return nil
	}
	return func(ctx context.Context, req Request) ([]ReadRow, error) {
		rows, err := read(ctx, req)
		if err != nil {
			return nil, err
		}
		out := make([]ReadRow, len(rows))
		for i, r := range rows {
			var untrusted bool
			if u, ok := any(r).(untrustedRow); ok {
				untrusted = u.isUntrusted()
			}
			out[i] = ReadRow{Values: r.values(), Untrusted: untrusted}
		}
		return out, nil
	}
}
