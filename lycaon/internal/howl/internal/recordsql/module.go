// Package recordsql serves host record relations as SQLite virtual
// tables. A write to one is only staged: the shell hands it to the host at
// COMMIT. Declaring, planning and explaining a relation call no reader; a
// reader runs only when a statement steps a cursor.
package recordsql

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	graph "github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"modernc.org/sqlite"
	lib "modernc.org/sqlite/lib"
	"modernc.org/sqlite/vtab"
)

// Origin identifies the root and snapshot backing one bound schema alias.
type Origin struct {
	RootID   string
	Snapshot string
}

// ReadOrigin records one non-coverage record relation read in a statement.
type ReadOrigin struct {
	Alias    string
	Relation recordrelations.Name
}

// CoverageRecord pairs one public coverage row with its internal statement,
// alias, root, and snapshot provenance.
type CoverageRecord struct {
	Statement int
	Alias     string
	RootID    string
	Snapshot  string
	Entry     recordrelations.CoverageEntry
}

// Module is registered on one per-invocation driver beside the graph module.
type Module struct {
	objects                map[string]relation
	readers                map[string]*recordrelations.Readers
	reach                  map[string]boundReach
	origins                map[string]Origin
	boundTables            map[string]map[string]bool
	statement              context.Context
	statementScope         *recordrelations.StatementScope
	readScope              *db.ReadScope
	statementNum           int
	reads                  map[string][]recordrelations.ReadRow
	budget                 graph.Budget
	held                   []func()
	readCols               map[string]map[string]bool
	stated                 map[string]bool
	untrusted              bool
	statementReads         []ReadOrigin
	statementCoverage      []CoverageRecord
	statementCoverageReads []CoverageRecord
	sessionCoverage        []CoverageRecord
	failure                error
	failureAlias           string
	// filters counts the statement's reads of a relation, and unlisted those
	// that compared a closed column with a value its declaration does not list.
	filters        map[tableRead]int
	unlisted       map[columnRead]*UnlistedValue
	staging        *stagingState
	savedReadCount map[string]int
	// Calls counts reader calls in the current statement.
	Calls int
}

// boundReach is what the session may read of one schema alias.
type boundReach struct {
	*recordrelations.Reach
	records bool
}

type tableRead struct{ alias, relation string }

type columnRead struct {
	tableRead
	column string
}

// UnlistedValue is a closed column every read of its relation compared with
// values outside its declared list.
type UnlistedValue struct {
	Alias, Relation, Column string
	Allowed                 []string
	reads                   int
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
	m := &Module{
		objects:     map[string]relation{},
		readers:     map[string]*recordrelations.Readers{},
		reach:       map[string]boundReach{},
		origins:     map[string]Origin{},
		boundTables: map[string]map[string]bool{},
		staging:     newStagingState(),
	}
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

// SetBudget charges the rows a statement keeps to budget until it ends.
func (m *Module) SetBudget(budget graph.Budget) { m.budget = budget }

// hold charges rows that later cursors of the statement read again.
func (m *Module) hold(ctx context.Context, alias string, rows []recordrelations.ReadRow) error {
	if m.budget == nil {
		return nil
	}
	const perRow, perValue = 64, 16
	var size int64
	for _, row := range rows {
		size += perRow
		for _, v := range row.Values {
			size += perValue
			switch v := v.(type) {
			case string:
				size += int64(len(v))
			case []byte:
				size += int64(len(v))
			}
		}
	}
	release, err := m.budget.Reserve(ctx, m.origins[alias].RootID, size)
	if err != nil {
		return err
	}
	m.held = append(m.held, release)
	return nil
}

func (m *Module) releaseHeld() {
	for _, release := range m.held {
		release()
	}
	m.held = nil
}

// Bind attaches the readers for one schema alias. A relation whose reader is
// not bound fails when a statement reads it.
func (m *Module) Bind(alias string, readers *recordrelations.Readers) error {
	if alias == "" || alias != strings.ToLower(alias) || m.readers[alias] != nil {
		return errors.New("invalid or duplicate record binding")
	}
	m.readers[alias] = readers
	if _, ok := m.origins[alias]; !ok {
		m.origins[alias] = Origin{RootID: alias}
	}
	return nil
}

// BindReach attaches the pinned Reach for one schema alias. records marks the
// records database.
func (m *Module) BindReach(alias string, r *recordrelations.Reach, records bool) {
	if r != nil {
		m.reach[alias] = boundReach{Reach: r, records: records}
	}
}

// SetOrigin binds the host root and optional versioned snapshot identity for
// one schema alias. When snapshot is empty, reads synthesize a statement-scoped
// identity so distinct unversioned Git or service reads do not collide on a
// database generation alone.
func (m *Module) SetOrigin(alias, rootID, snapshot string) {
	if alias == "" {
		return
	}
	if rootID == "" {
		rootID = alias
	}
	m.origins[alias] = Origin{RootID: rootID, Snapshot: snapshot}
}

// ReadSnapshot returns the actual read identity for alias when versioned, or a
// statement-scoped read identity for unversioned reads.
func (m *Module) ReadSnapshot(alias string) string {
	orig := m.origin(alias)
	if orig.Snapshot != "" {
		return orig.Snapshot
	}
	return fmt.Sprintf("records:%s:stmt:%d", orig.RootID, m.statementNum)
}

func (m *Module) origin(alias string) Origin {
	if o, ok := m.origins[alias]; ok && o.RootID != "" {
		return o
	}
	return Origin{RootID: alias}
}

// Unbind forgets an alias, for example after DETACH.
func (m *Module) Unbind(alias string) {
	delete(m.readers, alias)
	delete(m.reach, alias)
	if m.staging != nil {
		delete(m.staging.writable, strings.ToLower(alias))
	}
	delete(m.origins, alias)
	delete(m.boundTables, strings.ToLower(alias))
}

// Reference returns what a column of a writable relation refers to, or nil.
func (m *Module) Reference(alias, relation, column string) *recordrelations.ColumnReference {
	if m.staging == nil {
		return nil
	}
	rel, ok := m.staging.writable[strings.ToLower(alias)][strings.ToLower(relation)]
	if !ok {
		return nil
	}
	return rel.Write.Columns[column].References
}

// readsRow reports whether the actor behind alias can read the row that value
// stands for.
func (m *Module) readsRow(ctx context.Context, alias string, ref recordrelations.ColumnReference, value any) (bool, error) {
	target, ok := recordrelations.Lookup(string(ref.Relation))
	if !ok {
		return false, nil
	}
	reach, limited := m.reach[alias]
	if limited {
		if allowed, _ := reach.CanReadObject(string(target.Name), target.Database == recordrelations.RootDatabase); !allowed {
			return false, nil
		}
	}
	req := recordrelations.Request{Equal: map[string]any{ref.Column: value}}
	rows, _, err := m.readers[alias].ReadRows(ctx, target.Name, req)
	if err != nil {
		return false, err
	}
	if limited {
		rows, _ = reach.FilterReadRows(target.Name, rows, req, "")
	}
	at := slices.Index(target.Columns, ref.Column)
	return slices.ContainsFunc(rows, func(r recordrelations.ReadRow) bool {
		return at >= 0 && at < len(r.Values) && recordrelations.SameScalar(r.Values[at], value)
	}), nil
}

// HasBoundTable reports whether alias has a bound record virtual table named
// name, derived directly from structured Connect/Create bindings.
func (m *Module) HasBoundTable(alias, name string) bool {
	return m.boundTables[strings.ToLower(alias)][strings.ToLower(name)]
}

// BoundTableAliases returns the sorted schema aliases that currently host a
// bound record virtual table named name.
func (m *Module) BoundTableAliases(name string) []string {
	target := strings.ToLower(name)
	var out []string
	for alias, tables := range m.boundTables {
		if tables[target] {
			out = append(out, alias)
		}
	}
	slices.Sort(out)
	return out
}

// Begin starts a statement with an auto-incremented statement ordinal.
func (m *Module) Begin(ctx context.Context) {
	m.BeginStatement(ctx, m.statementNum+1)
}

// BeginStatement starts statement ordinal n: each reader runs at most once per
// distinct argument set within it.
func (m *Module) BeginStatement(ctx context.Context, statement int) {
	if m.statementScope != nil {
		m.statementScope.Close()
		m.statementScope = nil
	}
	if m.readScope != nil {
		m.readScope.Close()
		m.readScope = nil
	}
	stmtCtx, rs := db.WithReadScope(ctx)
	stmtCtx = recordrelations.WithStatementScope(stmtCtx)
	m.statement = stmtCtx
	m.statementScope = recordrelations.StatementScopeFrom(stmtCtx)
	m.readScope = rs
	m.statementNum = statement
	m.releaseHeld()
	m.reads = map[string][]recordrelations.ReadRow{}
	m.readCols, m.stated = nil, nil
	m.untrusted = false
	m.statementReads = nil
	m.statementCoverage = nil
	m.statementCoverageReads = nil
	m.Calls = 0
	m.failure = nil
	m.failureAlias = ""
	m.filters, m.unlisted = map[tableRead]int{}, map[columnRead]*UnlistedValue{}
	m.savedReadCount = map[string]int{}
}

// UnlistedValues returns the closed columns that no read of the current
// statement could match, in declared order.
func (m *Module) UnlistedValues() []UnlistedValue {
	var out []UnlistedValue
	for key, found := range m.unlisted {
		if found.reads == m.filters[key.tableRead] {
			out = append(out, *found)
		}
	}
	slices.SortFunc(out, func(a, b UnlistedValue) int {
		return cmp.Or(cmp.Compare(a.Alias, b.Alias), cmp.Compare(a.Relation, b.Relation), cmp.Compare(a.Column, b.Column))
	})
	return out
}

// noteFilter compares one read's pushed equalities with the closed columns.
func (m *Module) noteFilter(alias string, object schema.Object, equal map[string]any) {
	table := tableRead{alias: strings.ToLower(alias), relation: object.Name}
	m.filters[table]++
	for _, column := range object.Columns {
		value, compared := equal[column.Name].(string)
		if !compared || len(column.Allowed) == 0 || slices.Contains(column.Allowed, value) {
			continue
		}
		key := columnRead{tableRead: table, column: column.Name}
		found := m.unlisted[key]
		if found == nil {
			found = &UnlistedValue{Alias: table.alias, Relation: object.Name, Column: column.Name, Allowed: column.Allowed}
			m.unlisted[key] = found
		}
		found.reads++
	}
}

// ReadSavedRows reports whether the current statement read a saved row of
// relation, or a staged row that may hold the text of one. The agent's own
// staged text is not among them.
func (m *Module) ReadSavedRows(relation string) bool {
	if m == nil || m.savedReadCount == nil {
		return false
	}
	return m.savedReadCount[strings.ToLower(relation)] > 0
}

// StatementCoverage returns the typed incompleteness records recorded during
// the current statement, carrying statement, alias, root, and snapshot identity.
func (m *Module) StatementCoverage() []CoverageRecord {
	if len(m.statementCoverage) == 0 {
		return nil
	}
	return append([]CoverageRecord(nil), m.statementCoverage...)
}

// SessionCoverage returns the coverage records accumulated across statements
// in this invocation, bound to the statements and roots that produced them.
func (m *Module) SessionCoverage() []CoverageRecord {
	if len(m.sessionCoverage) == 0 {
		return nil
	}
	return append([]CoverageRecord(nil), m.sessionCoverage...)
}

// StatementCoverageReads returns the originating coverage records exposed by
// coverage queries during the current statement.
func (m *Module) StatementCoverageReads() []CoverageRecord {
	if len(m.statementCoverageReads) == 0 {
		return nil
	}
	return append([]CoverageRecord(nil), m.statementCoverageReads...)
}

// RecordDeliveryTruncation records typed budget coverage for every non-coverage
// record relation read during the current statement when the renderer cuts
// delivery.
func (m *Module) RecordDeliveryTruncation(subject string) []CoverageRecord {
	if len(m.statementReads) == 0 {
		return nil
	}
	added := make([]CoverageRecord, 0, len(m.statementReads))
	for _, rd := range m.statementReads {
		orig := m.origin(rd.Alias)
		rec := CoverageRecord{
			Statement: m.statementNum,
			Alias:     rd.Alias,
			RootID:    orig.RootID,
			Snapshot:  m.ReadSnapshot(rd.Alias),
			Entry: recordrelations.CoverageEntry{
				Relation: rd.Relation,
				Reason:   recordrelations.ReasonBudget,
				Subject:  subject,
				Count:    1,
			},
		}
		m.statementCoverage = append(m.statementCoverage, rec)
		m.sessionCoverage = append(m.sessionCoverage, rec)
		added = append(added, rec)
	}
	return added
}

// SetReadColumns records the authorizer-reported columns read per relation for
// the current statement so untrusted marking checks only columns actually read.
func (m *Module) SetReadColumns(cols map[string]map[string]bool) {
	m.readCols = cols
}

// SetStated records the text values the current statement itself contains, as
// literals or parameters.
func (m *Module) SetStated(values map[string]bool) { m.stated = values }

// Untrusted reports whether any cursor in the current statement fetched a row
// whose untrusted flag was set while an untrusted column of that relation was
// in the statement's read set.
func (m *Module) Untrusted() bool { return m.untrusted }

// Failure returns the typed cause of the statement's last failed read.
// SQLite carries only a message across the cursor boundary.
func (m *Module) Failure() error { return m.failure }

// FailureAlias returns the SQLite schema alias of the cursor that produced Failure.
func (m *Module) FailureAlias() string { return m.failureAlias }

// End releases the statement's rows.
func (m *Module) End() {
	if m.statementScope != nil {
		m.statementScope.Close()
		m.statementScope = nil
	}
	if m.readScope != nil {
		m.readScope.Close()
		m.readScope = nil
	}
	m.releaseHeld()
	m.statement, m.reads, m.readCols, m.stated = nil, nil, nil, nil
}

func (m *Module) Create(c vtab.Context, args []string) (vtab.Table, error) {
	if len(args) == 3 {
		if _, ok := m.objects[args[2]]; !ok {
			return nil, errors.New("unknown record declaration")
		}
	}
	return m.Connect(c, args)
}

func (m *Module) Connect(c vtab.Context, args []string) (vtab.Table, error) {
	if len(args) != 3 || args[0] != schema.RecordModule {
		return nil, errors.New("invalid module binding")
	}
	r, ok := m.objects[args[2]]
	if !ok {
		return sqlconn.Undeclared(c)
	}
	if err := c.Config(lib.SQLITE_VTAB_INNOCUOUS); err != nil {
		return nil, err
	}
	if err := c.Declare(r.object.SQL); err != nil {
		return nil, err
	}
	alias := strings.ToLower(args[1])
	if m.boundTables[alias] == nil {
		m.boundTables[alias] = map[string]bool{}
	}
	m.boundTables[alias][strings.ToLower(r.object.Name)] = true
	return &table{m: m, alias: args[1], rel: r}, nil
}

type table struct {
	m     *Module
	alias string
	rel   relation
}

// rowidColumn is the number SQLite gives the rowid in a constraint.
const rowidColumn = -1

// costMissing keeps a plan without a required value last. When SQLite has
// no other plan, Filter reports the missing value instead of reading.
const costMissing = 1e12

// readPlan is what BestIndex hands to Filter: the columns of the leading
// arguments, the lower bounds or the limit and offset that follow them, and the
// order.
type readPlan struct {
	Equal  []int   `json:"e,omitempty"`
	Above  []bound `json:"a,omitempty"`
	Limit  bool    `json:"l,omitempty"`
	Offset bool    `json:"o,omitempty"`
	Order  []order `json:"b,omitempty"`
}

// bound is a lower bound on a visible integer column.
type bound struct {
	Column  int  `json:"c"`
	AtLeast bool `json:"e,omitempty"`
}

type order struct {
	Column int  `json:"c"`
	Desc   bool `json:"d,omitempty"`
}

// BestIndex consumes every usable equality, and every lower bound on a visible
// integer column. Omit stays false, so SQLite rechecks each constraint against
// the returned rows.
func (t *table) BestIndex(info *vtab.IndexInfo) error {
	pinned := map[int]bool{}
	var plan readPlan
	arg := 0
	_, writable := t.writable()
	for i, c := range info.Constraints {
		if !c.Usable || c.Op != vtab.OpEQ || pinned[c.Column] || c.Column >= len(t.rel.object.Columns) {
			continue
		}
		if c.Column == rowidColumn && writable {
			pinned[c.Column] = true
			info.Constraints[i].ArgIndex = arg
			arg++
			plan.Equal = append(plan.Equal, c.Column)
			continue
		}
		if c.Column < 0 {
			continue
		}
		if t.rel.object.Columns[c.Column].Type == "TEXT" && c.Collation != "" && c.Collation != "BINARY" {
			continue
		}
		pinned[c.Column] = true
		info.Constraints[i].ArgIndex = arg
		if t.rel.object.Columns[c.Column].Hidden {
			info.Constraints[i].Omit = true
		}
		arg++
		plan.Equal = append(plan.Equal, c.Column)
	}
	t.planFirst(info, &plan, arg)
	if !plan.Limit {
		t.planBounds(info, &plan, arg)
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	info.IdxStr = string(encoded)
	info.EstimatedCost, info.EstimatedRows = 1000, 1000
	if len(plan.Equal) > 0 {
		info.EstimatedCost, info.EstimatedRows = 10, 10
	}
	if t.missing(pinned) != "" {
		info.IdxNum = 1
		info.EstimatedCost = costMissing
	}
	return nil
}

// planFirst takes the statement's limit when every other condition is one the
// reader is given. With any other condition SQLite drops rows after the read,
// and the first rows read are not the first rows of the answer.
func (t *table) planFirst(info *vtab.IndexInfo, plan *readPlan, arg int) {
	limit, offset := -1, -1
	for i, c := range info.Constraints {
		switch {
		case c.Op == vtab.OpLIMIT && c.Usable:
			limit = i
		case c.Op == vtab.OpOFFSET && c.Usable:
			offset = i
		case c.ArgIndex < 0, c.Column == rowidColumn:
			return
		}
	}
	if limit < 0 {
		return
	}
	for _, by := range info.OrderBy {
		if by.Column < 0 || by.Column >= len(t.rel.object.Columns) {
			return
		}
		plan.Order = append(plan.Order, order{Column: by.Column, Desc: by.Desc})
	}
	plan.Limit = true
	info.Constraints[limit].ArgIndex = arg
	if offset >= 0 {
		plan.Offset = true
		info.Constraints[offset].ArgIndex = arg + 1
	}
}

// planBounds tells the reader each lower bound. A reader does not filter by it,
// so a statement with one never hands over its limit.
func (t *table) planBounds(info *vtab.IndexInfo, plan *readPlan, arg int) {
	bounded := map[int]bool{}
	for i, c := range info.Constraints {
		if !c.Usable || (c.Op != vtab.OpGT && c.Op != vtab.OpGE) || bounded[c.Column] || c.Column < 0 || c.Column >= len(t.rel.object.Columns) {
			continue
		}
		if column := t.rel.object.Columns[c.Column]; column.Type != "INTEGER" || column.Hidden {
			continue
		}
		bounded[c.Column] = true
		info.Constraints[i].ArgIndex = arg
		arg++
		plan.Above = append(plan.Above, bound{Column: c.Column, AtLeast: c.Op == vtab.OpGE})
	}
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
func (t *table) Destroy() error    { return nil }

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
		c.t.m.failureAlias = c.t.alias
	}
	return err
}

func (c *cursor) filter(idxNum int, idxStr string, vals []vtab.Value) error {
	t := c.t
	ctx := t.m.statement
	if err := ctx.Err(); err != nil {
		return err
	}
	req, rowid, err := t.request(idxStr, vals)
	if err != nil {
		return err
	}
	req.Columns = t.m.readCols[t.rel.object.Name]
	// Table-valued arguments are text; optional (non-required) arguments also
	// accept NULL (for example scan_comparison(new_scan_id, NULL) to select the
	// default baseline). Any other value is a malformed argument.
	requiredArgs := map[string]bool{}
	for _, q := range t.rel.catalog.Requires {
		requiredArgs[q.Column] = true
	}
	for _, name := range t.rel.catalog.Arguments {
		if v, ok := req.Equal[name]; ok {
			if v == nil && !requiredArgs[name] {
				continue
			}
			if _, text := v.(string); !text {
				return &recordrelations.FilterRequiredError{
					Relation:  t.rel.catalog.Name,
					Column:    name,
					WrongType: v != nil,
				}
			}
		}
	}
	var scopeVal string
	if v, ok := req.Equal["scope"]; ok {
		scopeVal, _ = v.(string)
	}
	reach, limited := t.m.reach[t.alias]
	if limited {
		if allowed, denyErr := reach.CanReadObject(t.rel.object.Name, !reach.records); !allowed {
			return denyErr
		}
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
	if rowid != nil && c.showInserted(*rowid) {
		return nil
	}
	rel, writable := t.writable()
	var rows []recordrelations.ReadRow
	if !writable || !rel.Write.ReadsBackStagedOnly() {
		key := readCacheKey(t.alias, t.rel.object.Name, req)
		var ok bool
		rows, ok = t.m.reads[key]
		if !ok {
			switch t.rel.catalog.Name {
			case recordrelations.Coverage:
				raw := t.m.coverageRows()
				rows = make([]recordrelations.ReadRow, len(raw))
				for i, r := range raw {
					rows[i] = recordrelations.ReadRow{Values: r}
				}
			default:
				t.m.recordRead(t.alias, t.rel.catalog.Name)
				var cov []recordrelations.CoverageEntry
				var err error
				t.m.Calls++
				rows, cov, err = t.m.readers[t.alias].ReadRows(ctx, t.rel.catalog.Name, req)
				if err != nil {
					return err
				}
				t.m.recordCoverage(t.alias, cov)
			}
			visible := len(t.rel.catalog.Columns)
			for _, row := range rows {
				if len(row.Values) != visible {
					return fmt.Errorf("invalid width in %s", t.rel.object.Name)
				}
			}
			if limited {
				// A reader leaves out what its caller may not see and says so. A row
				// that still has to be dropped here makes the answer incomplete, except
				// when a worker-narrowed relation is read without an exact id. How many
				// rows were dropped is not for the caller to know.
				var withheld bool
				rows, withheld = reach.FilterReadRows(t.rel.catalog.Name, rows, req, scopeVal)
				if withheld && t.rel.catalog.Completeness.Allows(recordrelations.ReasonWithheld) {
					t.m.recordCoverage(t.alias, []recordrelations.CoverageEntry{{
						Relation: t.rel.catalog.Name, Reason: recordrelations.ReasonWithheld, Subject: string(t.rel.catalog.Name), Count: 1,
					}})
				}
			}
			if err := t.m.hold(ctx, t.alias, rows); err != nil {
				return err
			}
			t.m.reads[key] = rows
		}
		if len(rows) > 0 && t.m.savedReadCount != nil {
			t.m.savedReadCount[strings.ToLower(t.rel.object.Name)] += len(rows)
		}
	}
	t.m.noteFilter(t.alias, t.rel.object, req.Equal)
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

// request decodes a plan and its arguments. A rowid is not the reader's to
// compare, so it is returned apart from the request.
func (t *table) request(encoded string, vals []vtab.Value) (req recordrelations.Request, rowid *int64, err error) {
	cols := t.rel.object.Columns
	req = recordrelations.Request{Equal: map[string]any{}, Above: map[string]int64{}}
	var plan readPlan
	if err := json.Unmarshal([]byte(encoded), &plan); err != nil {
		return req, nil, fmt.Errorf("invalid record filter: %w", err)
	}
	args := len(plan.Equal) + len(plan.Above)
	for _, given := range []bool{plan.Limit, plan.Offset} {
		if given {
			args++
		}
	}
	if args != len(vals) {
		return req, nil, errors.New("invalid record filter")
	}
	for i, col := range plan.Equal {
		if col == rowidColumn {
			if id, ok := vals[i].(int64); ok {
				rowid = &id
			}
			continue
		}
		if col < 0 || col >= len(cols) {
			return req, nil, errors.New("invalid record filter")
		}
		req.Equal[cols[col].Name] = vals[i]
		if text, ok := vals[i].(string); ok && t.m.stated[text] {
			req.Stated = append(req.Stated, cols[col].Name)
		}
	}
	for i, by := range plan.Above {
		if by.Column < 0 || by.Column >= len(cols) {
			return req, nil, errors.New("invalid record filter")
		}
		// A bound of another type orders by SQLite's rules, which SQLite applies.
		if above, ok := vals[len(plan.Equal)+i].(int64); ok && above > math.MinInt64 {
			if by.AtLeast {
				above--
			}
			req.Above[cols[by.Column].Name] = above
		}
	}
	req.Columns = t.m.readCols[t.rel.object.Name]
	if !plan.Limit {
		return req, rowid, nil
	}
	count, whole := vals[len(plan.Equal)].(int64)
	var skip int64
	if plan.Offset {
		var ok bool
		skip, ok = vals[len(plan.Equal)+1].(int64)
		whole = whole && ok
	}
	skip = max(skip, 0)
	// SQLite reads a negative limit as no limit.
	if !whole || count < 0 || count > math.MaxInt64-skip {
		return req, rowid, nil
	}
	req.First = &recordrelations.First{Count: count + skip}
	for _, by := range plan.Order {
		if by.Column < 0 || by.Column >= len(cols) {
			return req, nil, errors.New("invalid record order")
		}
		req.First.By = append(req.First.By, recordrelations.Order{Column: cols[by.Column].Name, Desc: by.Desc})
	}
	return req, rowid, nil
}

// showInserted makes the row that this transaction inserted under rowid the only
// one. Looking it up reads no saved row.
func (c *cursor) showInserted(rowid int64) bool {
	t := c.t
	at := slices.IndexFunc(t.m.staging.mutations, func(r stagedRow) bool {
		return r.on(t, rowid) && r.Op == recordrelations.RequestInsert
	})
	if at < 0 {
		return false
	}
	row := t.m.staging.mutations[at]
	if row.fromSaved {
		t.m.savedReadCount[strings.ToLower(t.rel.object.Name)]++
	}
	values := make([]any, len(t.rel.catalog.Columns))
	for i, col := range t.rel.catalog.Columns {
		values[i] = recordrelations.CloneScalar(row.Values[col])
	}
	c.rows, c.rowIDs = []recordrelations.ReadRow{{Values: values, Untrusted: row.Copied}}, []int64{rowid}
	c.offset, c.args, c.untrustedEligible = 0, nil, t.hasUntrustedRead()
	c.observeRow()
	return true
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
func (m *Module) recordRead(alias string, rel recordrelations.Name) {
	rd := ReadOrigin{Alias: alias, Relation: rel}
	for _, existing := range m.statementReads {
		if existing == rd {
			return
		}
	}
	m.statementReads = append(m.statementReads, rd)
}

func (m *Module) recordCoverage(alias string, entries []recordrelations.CoverageEntry) {
	if len(entries) == 0 {
		return
	}
	orig := m.origin(alias)
	snap := m.ReadSnapshot(alias)
	for _, entry := range entries {
		rec := CoverageRecord{
			Statement: m.statementNum,
			Alias:     alias,
			RootID:    orig.RootID,
			Snapshot:  snap,
			Entry:     entry,
		}
		m.statementCoverage = append(m.statementCoverage, rec)
		m.sessionCoverage = append(m.sessionCoverage, rec)
	}
}

func (m *Module) coverageRows() [][]any {
	var out [][]any
	for _, rec := range m.sessionCoverage {
		m.statementCoverageReads = append(m.statementCoverageReads, rec)
		var subject any
		if rec.Entry.Subject != "" {
			subject = rec.Entry.Subject
		}
		out = append(out, []any{string(rec.Entry.Relation), string(rec.Entry.Reason), subject, rec.Entry.Count})
	}
	return out
}

// readCacheKey encodes alias, relation name, the limit and order, the lower
// bounds, and the full typed equality map unambiguously, so distinct filters
// (such as sha="a subject:b" vs sha="a" and subject="b", or int64(1) vs
// string("1")) never collide in the per-statement read cache while equal
// constraint sets reuse one reader call.
func readCacheKey(alias, object string, req recordrelations.Request) string {
	eq := req.Equal
	var b strings.Builder
	writeLenStr := func(s string) {
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte(';')
	}
	writeLenStr(alias)
	writeLenStr(object)
	if req.First != nil {
		writeLenStr(fmt.Sprintf("%d %+v", req.First.Count, req.First.By))
	} else {
		writeLenStr("")
	}
	for _, column := range slices.Sorted(maps.Keys(req.Above)) {
		writeLenStr(fmt.Sprintf("%s>%d", column, req.Above[column]))
	}
	writeLenStr("")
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
