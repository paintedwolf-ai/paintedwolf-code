// Package recordsql serves host record relations as SQLite virtual
// tables. A write to one is only staged: the shell hands it to the host at
// COMMIT. Declaring, planning and explaining a relation call no reader; a
// reader runs only when a statement steps a cursor.
package recordsql

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
	"modernc.org/sqlite/vtab"
)

// Module is registered on one per-invocation driver beside the graph module.
type Module struct {
	objects       map[string]relation
	readers       map[string]*recordrelations.Readers
	reach         map[string]*recordrelations.Reach
	statement     context.Context
	reads         map[string][]recordrelations.ReadRow
	readCols      map[string]map[string]bool
	untrusted     bool
	failure       error
	staging       *stagingState
	baseReadCount map[string]int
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
	m := &Module{objects: map[string]relation{}, readers: map[string]*recordrelations.Readers{}, reach: map[string]*recordrelations.Reach{}, staging: newStagingState()}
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

// BindReach attaches the pinned Reach for one schema alias.
func (m *Module) BindReach(alias string, r *recordrelations.Reach) {
	if r != nil {
		m.reach[alias] = r
	}
}

// Unbind forgets an alias, for example after DETACH.
func (m *Module) Unbind(alias string) {
	delete(m.readers, alias)
	delete(m.reach, alias)
	if m.staging != nil {
		delete(m.staging.specs, strings.ToLower(alias))
	}
}

// Begin starts a statement: each reader runs at most once per distinct
// argument set within it.
func (m *Module) Begin(ctx context.Context) {
	m.statement, m.reads, m.readCols, m.untrusted, m.Calls, m.failure, m.baseReadCount = ctx, map[string][]recordrelations.ReadRow{}, nil, false, 0, nil, map[string]int{}
}

// ReadBaseRows reports whether the current statement read at least one row
// from the backing host reader for relation (as opposed to only reading back
// its own staged rows).
func (m *Module) ReadBaseRows(relation string) bool {
	if m == nil || m.baseReadCount == nil {
		return false
	}
	return m.baseReadCount[strings.ToLower(relation)] > 0
}

// SetReadColumns records the authorizer-reported columns read per relation for
// the current statement so untrusted marking checks only columns actually read.
func (m *Module) SetReadColumns(cols map[string]map[string]bool) {
	m.readCols = cols
}

// Untrusted reports whether any cursor in the current statement fetched a row
// whose untrusted flag was set while an untrusted column of that relation was
// in the statement's read set.
func (m *Module) Untrusted() bool { return m.untrusted }

// Failure returns the typed cause of the statement's last failed read.
// SQLite carries only a message across the cursor boundary.
func (m *Module) Failure() error { return m.failure }

// End releases the statement's rows.
func (m *Module) End() { m.statement, m.reads, m.readCols = nil, nil, nil }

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
	t                 *table
	rows              []recordrelations.ReadRow
	rowIDs            []int64
	args              []any
	offset            int
	untrustedEligible bool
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
	var scopeVal string
	if v, ok := req.Equal["scope"]; ok {
		scopeVal, _ = v.(string)
	}
	if reach := t.m.reach[t.alias]; reach != nil {
		if denyErr := reach.CheckWidening(t.rel.catalog.Name, scopeVal); denyErr != nil {
			return denyErr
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
	spec, writable := t.writeSpec()
	var rows []recordrelations.ReadRow
	if !writable || !spec.ReadBackStagedOnly {
		key := readCacheKey(t.alias, t.rel.object.Name, req.Equal)
		var ok bool
		rows, ok = t.m.reads[key]
		if !ok {
			var err error
			t.m.Calls++
			rows, err = t.m.readers[t.alias].ReadRows(ctx, t.rel.catalog.Name, req)
			if err != nil {
				return err
			}
			visible := len(t.rel.catalog.Columns)
			for _, row := range rows {
				if len(row.Values) != visible {
					return fmt.Errorf("invalid width in %s", t.rel.object.Name)
				}
			}
			if reach := t.m.reach[t.alias]; reach != nil {
				rows = reach.FilterReadRows(t.rel.catalog.Name, rows, scopeVal)
			}
			t.m.reads[key] = rows
		}
		if len(rows) > 0 && t.m.baseReadCount != nil {
			t.m.baseReadCount[strings.ToLower(t.rel.object.Name)] += len(rows)
		}
	}
	c.rows, c.rowIDs = t.overlayStagedRows(rows)
	c.offset = 0
	c.untrustedEligible = t.hasUntrustedRead()
	c.observeRow()
	c.args = make([]any, len(t.rel.catalog.Arguments))
	for i, name := range t.rel.catalog.Arguments {
		c.args[i] = req.Equal[name]
	}
	return nil
}

func (t *table) hasUntrustedRead() bool {
	if len(t.rel.catalog.Untrusted) == 0 || t.m.readCols == nil {
		return false
	}
	cols := t.m.readCols[t.rel.object.Name]
	if len(cols) == 0 {
		return false
	}
	for _, col := range t.rel.catalog.Untrusted {
		if cols[col] {
			return true
		}
	}
	return false
}

func (c *cursor) observeRow() {
	if c.untrustedEligible && !c.Eof() && c.rows[c.offset].Untrusted {
		c.t.m.untrusted = true
	}
}

func (c *cursor) Next() error {
	c.offset++
	c.observeRow()
	return c.t.m.statement.Err()
}
func (c *cursor) Eof() bool { return c.offset >= len(c.rows) }
func (c *cursor) Column(col int) (vtab.Value, error) {
	if c.Eof() {
		return nil, errors.New("exhausted cursor")
	}
	c.observeRow()
	row := c.rows[c.offset].Values
	switch {
	case col >= 0 && col < len(row):
		return row[col], nil
	case col >= len(row) && col-len(row) < len(c.args):
		return c.args[col-len(row)], nil
	}
	return nil, errors.New("invalid record column")
}
func (c *cursor) Rowid() (int64, error) {
	if c.offset >= 0 && c.offset < len(c.rowIDs) {
		return c.rowIDs[c.offset], nil
	}
	return int64(c.offset + 1), nil
}
func (c *cursor) Close() error { c.rows, c.rowIDs, c.args = nil, nil, nil; return nil }

// readCacheKey encodes alias, relation name, and the full typed equality map
// unambiguously so distinct filters (such as sha="a subject:b" vs sha="a" and
// subject="b", or int64(1) vs string("1")) never collide in the per-statement
// read cache while equal constraint sets reuse one reader call.
func readCacheKey(alias, object string, eq map[string]any) string {
	var b strings.Builder
	writeLenStr := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte(';')
	}
	writeLenStr(alias)
	writeLenStr(object)
	keys := make([]string, 0, len(eq))
	for k := range eq {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	b.WriteString(strconv.Itoa(len(keys)))
	b.WriteByte(';')
	for _, k := range keys {
		writeLenStr(k)
		switch v := eq[k].(type) {
		case nil:
			b.WriteString("N;")
		case int64:
			b.WriteString("I:")
			b.WriteString(strconv.FormatInt(v, 10))
			b.WriteByte(';')
		case float64:
			b.WriteString("F:")
			b.WriteString(strconv.FormatUint(math.Float64bits(v), 16))
			b.WriteByte(';')
		case string:
			b.WriteString("S:")
			writeLenStr(v)
		case []byte:
			b.WriteString("B:")
			b.WriteString(strconv.Itoa(len(v)))
			b.WriteByte(':')
			b.Write(v)
			b.WriteByte(';')
		default:
			b.WriteString("O:")
			writeLenStr(fmt.Sprintf("%T=%v", v, v))
		}
	}
	return b.String()
}
