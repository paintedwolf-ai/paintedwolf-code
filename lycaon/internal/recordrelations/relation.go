package recordrelations

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/policycode"
)

type statementScopeKey struct{}

// StatementScope identifies one SQL statement execution, so a reader can share
// a pinned read snapshot within a statement and release it when the statement ends.
type StatementScope struct {
	mu      sync.Mutex
	closed  bool
	shared  map[any]any
	onClose []func()
}

// OnClose registers fn to run when the statement ends. If the statement has
// already ended, fn runs immediately.
func (s *StatementScope) OnClose(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		fn()
		return
	}
	s.onClose = append(s.onClose, fn)
	s.mu.Unlock()
}

// Close runs all registered cleanup callbacks once in reverse order.
func (s *StatementScope) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	fns := s.onClose
	s.onClose = nil
	s.mu.Unlock()
	for i := len(fns) - 1; i >= 0; i-- {
		fns[i]()
	}
}

// WithStatementScope attaches a fresh StatementScope to ctx for one statement.
func WithStatementScope(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, statementScopeKey{}, &StatementScope{shared: map[any]any{}})
}

// StatementScopeFrom returns the active StatementScope, or nil outside a statement.
func StatementScopeFrom(ctx context.Context) *StatementScope {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(statementScopeKey{}).(*StatementScope)
	return s
}

// Shared returns the statement's value for key, opening it on first use. The
// statement releases it. Outside a statement the caller does, through the
// returned function.
func Shared[T any](ctx context.Context, key any, open func(context.Context) (T, func(), error)) (T, func(), error) {
	s := StatementScopeFrom(ctx)
	if s == nil {
		return open(ctx)
	}
	if value, ok := s.shared[key].(T); ok {
		return value, func() {}, nil
	}
	value, release, err := open(ctx)
	if err != nil {
		return value, func() {}, err
	}
	s.shared[key] = value
	s.OnClose(release)
	return value, func() {}, nil
}

// Relation is the compiled form of one catalog entry and its DDL columns.
type Relation struct {
	Name                Name
	Database            Database
	Kind                Kind
	FurtherKinds        []Kind
	Owner               string
	ExecutionCapability ExecutionCapability
	Evidence            Evidence
	ReadColumns         ReadColumns
	Untrusted           []string
	Persistable         bool
	Completeness        Completeness
	Requires            []Require
	// Columns are the visible DDL columns in order; Arguments are the hidden
	// columns that carry table-valued arguments, after them.
	Columns   []string
	Arguments []string
	// Write declares how a relation may be written. Nil means read-only.
	Write *WriteSpec
}

// Kinds returns every kind that a row of the relation can have, its own first.
func (r Relation) Kinds() []Kind {
	return append([]Kind{r.Kind}, r.FurtherKinds...)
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

// ValidWriteOperation reports whether a compiled relation declares the operation.
func ValidWriteOperation(id string) bool {
	return slices.ContainsFunc(compiled, func(r Relation) bool {
		return r.Write != nil && slices.ContainsFunc(r.Write.Operations, func(op WriteOperation) bool { return op.ID == id })
	})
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

// WriteService names the one service that applies every write of a relation.
func WriteService(name Name) (string, error) {
	rel, ok := Lookup(string(name))
	if !ok || rel.Write == nil || len(rel.Write.Operations) == 0 {
		return "", fmt.Errorf("relation %s has no writes", name)
	}
	service := rel.Write.Operations[0].Service
	for _, op := range rel.Write.Operations[1:] {
		if op.Service != service {
			return "", fmt.Errorf("relation %s has writes of two services", name)
		}
	}
	return service, nil
}

// Request carries the equality constraints SQLite pushed to a read, keyed by
// column or argument name. Values are SQLite values (string, int64, float64,
// []byte or nil).
type Request struct {
	Equal map[string]any
	// Above holds a lower bound per integer column: the statement keeps only
	// rows whose value is greater. SQLite still filters, so a reader uses it
	// only to tell whether rows it lost were asked for.
	Above map[string]int64
	// Stated names the columns of Equal whose value the statement itself
	// contains, instead of only taking it from another relation's row.
	Stated []string
	// Columns names the columns the statement reads, or is nil when they are
	// not known. A reader may leave any other column empty.
	Columns map[string]bool
	// First is set when the statement needs only the first rows of an order.
	// SQLite still orders and limits the rows, so a reader may ignore it.
	First *First
}

// Reads reports whether the statement may read a column.
func (r Request) Reads(column string) bool { return r.Columns == nil || r.Columns[column] }

// States reports whether the statement itself contains a column's value.
func (r Request) States(column string) bool { return slices.Contains(r.Stated, column) }

// First asks for the first Count rows ordered by By. Without By, any Count
// rows answer the statement.
type First struct {
	Count int64
	By    []Order
}

// Order is one column of an ORDER BY.
type Order struct {
	Column string
	Desc   bool
}

// FilterRequiredError reports a read without a value it requires, or with an
// argument whose type is not text. Column is a required column or table-valued
// argument.
type FilterRequiredError struct {
	Relation  Name
	Column    string
	WrongType bool
}

func (e *FilterRequiredError) Error() string {
	if e.WrongType {
		return fmt.Sprintf("record relation %s requires text for %s", e.Relation, e.Column)
	}
	return fmt.Sprintf("record relation %s requires %s", e.Relation, e.Column)
}

// RequiresColumn reports whether column is a required filter or argument of r.
func (r Relation) RequiresColumn(column string) bool {
	for _, q := range r.Requires {
		if q.Column == column {
			return true
		}
	}
	return false
}

// ErrNoReader reports a relation whose reader is not bound in this session.
var ErrNoReader = errors.New("record relation has no reader")

// CodedError is implemented by domain-typed reader failures (such as
// SCAN_COMPARE_*, SCAN_PASS_NOT_FOUND, SCAN_NOT_FOUND, SCAN_NOT_COMPLETE,
// SCAN_ACCOUNTING_NOT_IN_WORKFLOW) that surface through the command database
// stop channel with their typed code and facts.
type CodedError interface {
	error
	RejectCode() policycode.Code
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
type reader func(context.Context, Request) ([]ReadRow, []CoverageEntry, error)

// ReadRows calls the reader bound for a relation once and returns its rows
// with per-row untrusted flags in visible column order alongside any typed
// coverage gaps.
func (r *Readers) ReadRows(ctx context.Context, name Name, req Request) ([]ReadRow, []CoverageEntry, error) {
	if r == nil {
		return nil, nil, ErrNoReader
	}
	read := r.reader(name)
	if read == nil {
		return nil, nil, ErrNoReader
	}
	return read(ctx, req)
}

// Read calls the reader bound for a relation once and returns its rows as
// SQLite values in visible column order alongside any typed coverage gaps.
func (r *Readers) Read(ctx context.Context, name Name, req Request) ([][]any, []CoverageEntry, error) {
	rows, cov, err := r.ReadRows(ctx, name, req)
	if err != nil {
		return nil, nil, err
	}
	out := make([][]any, len(rows))
	for i, row := range rows {
		out[i] = row.Values
	}
	return out, cov, nil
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

func adapt[T row](name Name, read func(context.Context, Request) ([]T, []Incomplete, error)) reader {
	if read == nil {
		return nil
	}
	return func(ctx context.Context, req Request) ([]ReadRow, []CoverageEntry, error) {
		rel, ok := Lookup(string(name))
		if !ok {
			return nil, nil, fmt.Errorf("unknown record relation %s", name)
		}
		rows, incomplete, err := read(ctx, req)
		if err != nil {
			return nil, nil, err
		}
		coverage, err := validateIncomplete(rel, incomplete)
		if err != nil {
			return nil, nil, err
		}
		out := make([]ReadRow, len(rows))
		for i, r := range rows {
			var untrusted bool
			if u, ok := any(r).(untrustedRow); ok {
				untrusted = u.isUntrusted()
			}
			out[i] = ReadRow{Values: r.values(), Untrusted: untrusted}
		}
		return out, coverage, nil
	}
}
