// Package recordsql serves host record relations as read-only SQLite virtual
// tables. Declaring, planning and explaining a relation call no reader; a
// reader runs only when a statement steps a cursor.
package recordsql

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
	"modernc.org/sqlite/vtab"
)

// Module is registered on one per-invocation driver beside the graph module.
type Module struct {
	objects           map[string]relation
	readers           map[string]*recordrelations.Readers
	statement         context.Context
	reads             map[string][][]any
	statementCoverage []recordrelations.CoverageEntry
	sessionCoverage   []recordrelations.CoverageEntry
	failure           error
	// Calls counts reader calls in the current statement.
	Calls int
}

type relation struct {
	object  schema.Object
	catalog recordrelations.Relation
}

// Register joins the catalog, the DDL and the reader slots, then registers
// the module. It fails unless every relation closes over one name.
func Register(d *sqlite.Driver) (*Module, error) {
	roots, err := schema.Objects()
	if err != nil {
		return nil, err
	}
	records, err := schema.Records()
	if err != nil {
		return nil, err
	}
	tables := map[recordrelations.Name]recordrelations.Table{}
	m := &Module{objects: map[string]relation{}, readers: map[string]*recordrelations.Readers{}}
	for _, o := range append(roots, records...) {
		if o.Kind != schema.Record {
			continue
		}
		t := recordrelations.Table{Database: recordrelations.RootDatabase}
		if o.Records {
			t.Database = recordrelations.RecordsDatabase
		}
		for _, c := range o.Columns {
			t.Columns = append(t.Columns, recordrelations.Column{Name: c.Name, Type: c.Type, Required: c.Required, Hidden: c.Hidden})
		}
		tables[recordrelations.Name(o.Name)] = t
		r, _ := recordrelations.Lookup(o.Name)
		m.objects[o.Name] = relation{object: o, catalog: r}
	}
	if err := recordrelations.Verify(tables); err != nil {
		return nil, err
	}
	if err := d.RegisterModule(schema.RecordModule, m); err != nil {
		return nil, err
	}
	return m, nil
}

// Bind attaches the readers for one schema alias. A relation whose reader is
// not bound fails when a statement reads it.
func (m *Module) Bind(alias string, readers *recordrelations.Readers) error {
	if alias == "" || alias != strings.ToLower(alias) || m.readers[alias] != nil {
		return errors.New("invalid or duplicate record binding")
	}
	m.readers[alias] = readers
	return nil
}

// Unbind forgets an alias, for example after DETACH.
func (m *Module) Unbind(alias string) { delete(m.readers, alias) }

// Begin starts a statement: each reader runs at most once per distinct
// argument set within it.
func (m *Module) Begin(ctx context.Context) {
	m.statement, m.reads, m.statementCoverage, m.Calls, m.failure = ctx, map[string][][]any{}, nil, 0, nil
}

// StatementCoverage returns the typed incompleteness entries recorded by
// readers during the current statement.
func (m *Module) StatementCoverage() []recordrelations.CoverageEntry {
	if len(m.statementCoverage) == 0 {
		return nil
	}
	return append([]recordrelations.CoverageEntry(nil), m.statementCoverage...)
}

// SessionCoverage returns the coverage entries accumulated across statements
// in this invocation, bound to the statements that produced them.
func (m *Module) SessionCoverage() []recordrelations.CoverageEntry {
	if len(m.sessionCoverage) == 0 {
		return nil
	}
	return append([]recordrelations.CoverageEntry(nil), m.sessionCoverage...)
}

// Failure returns the typed cause of the statement's last failed read.
// SQLite carries only a message across the cursor boundary.
func (m *Module) Failure() error { return m.failure }

// End releases the statement's rows.
func (m *Module) End() { m.statement, m.reads = nil, nil }

func (m *Module) Create(c vtab.Context, args []string) (vtab.Table, error) { return m.Connect(c, args) }
func (m *Module) Connect(c vtab.Context, args []string) (vtab.Table, error) {
	if len(args) != 3 || args[0] != schema.RecordModule {
		return nil, errors.New("invalid module binding")
	}
	r, ok := m.objects[args[2]]
	if !ok {
		return nil, errors.New("unknown record declaration")
	}
	if err := c.Declare(r.object.SQL); err != nil {
		return nil, err
	}
	return &table{m: m, alias: args[1], rel: r}, nil
}

type table struct {
	m     *Module
	alias string
	rel   relation
}

// costMissing keeps a plan without a required value last. When SQLite has
// no other plan, Filter reports the missing value instead of reading.
const costMissing = 1e12

// BestIndex consumes every usable equality. Omit stays false, so SQLite
// rechecks each constraint against the returned rows.
func (t *table) BestIndex(info *vtab.IndexInfo) error {
	pinned := map[int]bool{}
	var used []string
	arg := 0
	for i, c := range info.Constraints {
		if !c.Usable || c.Op != vtab.OpEQ || pinned[c.Column] || c.Column < 0 || c.Column >= len(t.rel.object.Columns) {
			continue
		}
		if t.rel.object.Columns[c.Column].Type == "TEXT" && c.Collation != "" && c.Collation != "BINARY" {
			continue
		}
		pinned[c.Column] = true
		info.Constraints[i].ArgIndex = arg
		arg++
		used = append(used, strconv.Itoa(c.Column))
	}
	info.IdxStr = strings.Join(used, ",")
	info.EstimatedCost, info.EstimatedRows = 1000, 1000
	if len(used) > 0 {
		info.EstimatedCost, info.EstimatedRows = 10, 10
	}
	if t.missing(pinned) != "" {
		info.IdxNum = 1
		info.EstimatedCost = costMissing
	}
	return nil
}

func (t *table) missing(pinned map[int]bool) string {
	for _, q := range t.rel.catalog.Requires {
		if !pinned[t.rel.object.Position(q.Column)] {
			return q.Column
		}
	}
	return ""
}

func (t *table) Open() (vtab.Cursor, error) {
	if t.m.statement == nil {
		return nil, errors.New("record read was not prepared")
	}
	return &cursor{t: t}, nil
}
func (t *table) Disconnect() error { return nil }
func (t *table) Destroy() error    { return errors.New("protected record relation") }

type cursor struct {
	t      *table
	rows   [][]any
	args   []any
	offset int
}

func (c *cursor) Filter(idxNum int, idxStr string, vals []vtab.Value) error {
	err := c.filter(idxNum, idxStr, vals)
	if err != nil {
		c.t.m.failure = err
	}
	return err
}

func (c *cursor) filter(idxNum int, idxStr string, vals []vtab.Value) error {
	t := c.t
	ctx := t.m.statement
	if err := ctx.Err(); err != nil {
		return err
	}
	cols := t.rel.object.Columns
	req := recordrelations.Request{Equal: map[string]any{}}
	if idxStr != "" {
		for i, field := range strings.Split(idxStr, ",") {
			col, err := strconv.Atoi(field)
			if err != nil || col < 0 || col >= len(cols) || i >= len(vals) {
				return errors.New("invalid record filter")
			}
			req.Equal[cols[col].Name] = vals[i]
		}
	}
	// Table-valued arguments are text; any other value is a malformed argument.
	for _, name := range t.rel.catalog.Arguments {
		if v, ok := req.Equal[name]; ok {
			if _, text := v.(string); !text {
				return &recordrelations.FilterRequiredError{Relation: t.rel.catalog.Name, Column: name}
			}
		}
	}
	if idxNum == 1 {
		pinned := map[int]bool{}
		for name := range req.Equal {
			pinned[t.rel.object.Position(name)] = true
		}
		if column := t.missing(pinned); column != "" {
			return &recordrelations.FilterRequiredError{Relation: t.rel.catalog.Name, Column: column}
		}
	}
	key := t.alias + "\x00" + t.rel.object.Name + "\x00" + fmt.Sprint(req.Equal)
	rows, ok := t.m.reads[key]
	if !ok {
		switch t.rel.catalog.Name {
		case recordrelations.Coverage:
			rows = t.m.coverageRows()
		case recordrelations.Diagnostics:
			if t.m.readers[t.alias] != nil && t.m.readers[t.alias].Diagnostics != nil {
				var cov []recordrelations.CoverageEntry
				var err error
				t.m.Calls++
				rows, cov, err = t.m.readers[t.alias].Read(ctx, t.rel.catalog.Name, req)
				if err != nil {
					return err
				}
				t.m.recordCoverage(cov)
			}
		default:
			var cov []recordrelations.CoverageEntry
			var err error
			t.m.Calls++
			rows, cov, err = t.m.readers[t.alias].Read(ctx, t.rel.catalog.Name, req)
			if err != nil {
				return err
			}
			t.m.recordCoverage(cov)
		}
		visible := len(t.rel.catalog.Columns)
		for _, row := range rows {
			if len(row) != visible {
				return fmt.Errorf("invalid width in %s", t.rel.object.Name)
			}
		}
		t.m.reads[key] = rows
	}
	c.rows, c.offset = rows, 0
	c.args = make([]any, len(t.rel.catalog.Arguments))
	for i, name := range t.rel.catalog.Arguments {
		c.args[i] = req.Equal[name]
	}
	return nil
}

func (c *cursor) Next() error {
	c.offset++
	return c.t.m.statement.Err()
}
func (c *cursor) Eof() bool { return c.offset >= len(c.rows) }
func (c *cursor) Column(col int) (vtab.Value, error) {
	if c.Eof() {
		return nil, errors.New("exhausted cursor")
	}
	row := c.rows[c.offset]
	switch {
	case col >= 0 && col < len(row):
		return row[col], nil
	case col >= len(row) && col-len(row) < len(c.args):
		return c.args[col-len(row)], nil
	}
	return nil, errors.New("invalid record column")
}
func (c *cursor) Rowid() (int64, error) { return int64(c.offset + 1), nil }
func (m *Module) recordCoverage(entries []recordrelations.CoverageEntry) {
	if len(entries) == 0 {
		return
	}
	m.statementCoverage = append(m.statementCoverage, entries...)
	m.sessionCoverage = append(m.sessionCoverage, entries...)
}

func (m *Module) coverageRows() [][]any {
	if len(m.sessionCoverage) == 0 {
		return nil
	}
	out := make([][]any, len(m.sessionCoverage))
	for i, e := range m.sessionCoverage {
		var subject any
		if e.Subject != "" {
			subject = e.Subject
		}
		out[i] = []any{string(e.Relation), string(e.Reason), subject, e.Count}
	}
	return out
}

func (c *cursor) Close() error { c.rows, c.args = nil, nil; return nil }
