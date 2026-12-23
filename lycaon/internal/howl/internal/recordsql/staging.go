package recordsql

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite/vtab"
)

// stagedRow is one request with the row identity SQLite knows it by.
type stagedRow struct {
	alias string
	rowID int64
	recordrelations.WriteRequest
}

func (r stagedRow) on(t *table, rowID int64) bool {
	return r.alias == t.alias && string(r.Relation) == t.rel.object.Name && r.rowID == rowID
}

// IDMinter allocates a session-monotonic, never-reused host ID for a staged
// INSERT. Minted IDs are never rolled back on statement error, savepoint
// rollback, or transaction rollback.
type IDMinter func(ctx context.Context, relation, column string) (any, error)

// CopyCheck validates a staged row against the host invocation's copy-refusal
// policy before the row enters transaction staging.
type CopyCheck func(relation string, columns []string, values map[string]any) error

// stagedRowKey uniquely identifies a row within a transaction by schema alias,
// relation name, and SQLite rowid.
type stagedRowKey struct {
	alias    string
	relation string
	rowID    int64
}

// stagedIdentityKey maps a base row's stable typed identity within (alias,
// relation) to a transaction-stable SQLite rowid so filtered scans and
// unfiltered scans never alias different rows to the same positional rowid.
type stagedIdentityKey struct {
	alias    string
	relation string
	key      string
}

// stagedSnapshot holds a deep-copied savepoint state of staged mutations.
type stagedSnapshot struct {
	name      string
	mutations []stagedRow
	baseRows  map[stagedRowKey][]any
}

type stagingState struct {
	specs         map[string]map[string]recordrelations.WriteSpec // alias -> folded relation -> spec
	minter        IDMinter
	copyCheck     CopyCheck
	nextBaseRowID int64
	nextRowID     int64
	mutations     []stagedRow
	baseRows      map[stagedRowKey][]any      // rowids read from backing store during this tx
	rowIdentity   map[stagedIdentityKey]int64 // stable typed row identity -> base rowid
	stmtSnap      *stagedSnapshot             // statement-level rollback snapshot
	spNamed       []stagedSnapshot            // named savepoints
	written       map[string]map[string]bool  // folded relation -> columns the INSERT names
}

const (
	baseRowIDBase   int64 = 1 << 30
	stagedRowIDBase int64 = 1 << 40
)

func newStagingState() *stagingState {
	return &stagingState{
		specs:         map[string]map[string]recordrelations.WriteSpec{},
		nextBaseRowID: baseRowIDBase,
		nextRowID:     stagedRowIDBase,
		baseRows:      map[stagedRowKey][]any{},
		rowIdentity:   map[stagedIdentityKey]int64{},
	}
}

// BindWriteSpecs attaches writable relation specs for one schema alias.
func (m *Module) BindWriteSpecs(alias string, specs map[string]recordrelations.WriteSpec) {
	if m.staging == nil {
		m.staging = newStagingState()
	}
	alias = strings.ToLower(alias)
	if len(specs) == 0 {
		delete(m.staging.specs, alias)
		return
	}
	dst := make(map[string]recordrelations.WriteSpec, len(specs))
	for k, v := range specs {
		c := v.Canonicalize()
		name := strings.ToLower(k)
		if c.Relation == "" {
			c.Relation = recordrelations.Name(name)
		}
		dst[name] = c
	}
	m.staging.specs[alias] = dst
}

// SetIDMinter sets the host ID minter used for host-owned ID columns on INSERT.
func (m *Module) SetIDMinter(fn IDMinter) {
	if m.staging == nil {
		m.staging = newStagingState()
	}
	m.staging.minter = fn
}

// SetCopyCheck sets the pre-stage copy-protection validator.
func (m *Module) SetCopyCheck(fn CopyCheck) {
	if m.staging == nil {
		m.staging = newStagingState()
	}
	m.staging.copyCheck = fn
}

// StagedRequests returns the current transaction's requests in the order their
// statements ran.
func (m *Module) StagedRequests() []recordrelations.WriteRequest {
	if m == nil || m.staging == nil {
		return nil
	}
	out := make([]recordrelations.WriteRequest, len(m.staging.mutations))
	for i, r := range m.staging.mutations {
		out[i] = r.Clone()
	}
	return out
}

// SetWrittenColumns names the columns the next INSERT writes, by relation. It
// tells an explicit NULL from a column the statement left out.
func (m *Module) SetWrittenColumns(cols map[string]map[string]bool) { m.staging.written = cols }

// DiscardStaged clears all staged mutations, savepoints, and base-row snapshots
// for the open transaction. Never rolls back nextRowID or IDMinter.
func (m *Module) DiscardStaged() {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.mutations = nil
	m.staging.baseRows = map[stagedRowKey][]any{}
	m.staging.rowIdentity = map[stagedIdentityKey]int64{}
	m.staging.stmtSnap = nil
	m.staging.spNamed = nil
}

// BeginStatementWrite snapshots staged mutations before executing a DML
// statement so a mid-statement failure inside an explicit transaction rolls
// back only that statement while preserving earlier statements and savepoints.
func (m *Module) BeginStatementWrite() {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.stmtSnap = &stagedSnapshot{
		mutations: cloneStaged(m.staging.mutations),
		baseRows:  cloneBaseRows(m.staging.baseRows),
	}
}

// RollbackStatementWrite restores staged mutations to the snapshot taken by
// BeginStatementWrite. Never rolls back nextRowID, rowIdentity, or IDMinter.
func (m *Module) RollbackStatementWrite() {
	if m == nil || m.staging == nil || m.staging.stmtSnap == nil {
		return
	}
	snap := m.staging.stmtSnap
	m.staging.mutations = cloneStaged(snap.mutations)
	m.staging.baseRows = cloneBaseRows(snap.baseRows)
	m.staging.stmtSnap = nil
}

// CommitStatementWrite clears the statement-level snapshot after a DML
// statement succeeds.
func (m *Module) CommitStatementWrite() {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.stmtSnap = nil
}

// PushSavepoint records a named savepoint snapshot across all staged relations.
func (m *Module) PushSavepoint(name string) {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.spNamed = append(m.staging.spNamed, stagedSnapshot{
		name:      strings.ToLower(name),
		mutations: cloneStaged(m.staging.mutations),
		baseRows:  cloneBaseRows(m.staging.baseRows),
	})
}

// RollbackSavepoint restores staged mutations to the named savepoint while
// keeping the savepoint itself active (matching SQLite ROLLBACK TO semantics).
func (m *Module) RollbackSavepoint(name string) {
	if m == nil || m.staging == nil {
		return
	}
	target := strings.ToLower(name)
	for i := len(m.staging.spNamed) - 1; i >= 0; i-- {
		if m.staging.spNamed[i].name == target {
			snap := m.staging.spNamed[i]
			m.staging.mutations = cloneStaged(snap.mutations)
			m.staging.baseRows = cloneBaseRows(snap.baseRows)
			m.staging.spNamed = m.staging.spNamed[:i+1]
			return
		}
	}
}

// ReleaseSavepoint drops the named savepoint and any nested savepoints above it.
func (m *Module) ReleaseSavepoint(name string) {
	if m == nil || m.staging == nil {
		return
	}
	target := strings.ToLower(name)
	for i := len(m.staging.spNamed) - 1; i >= 0; i-- {
		if m.staging.spNamed[i].name == target {
			m.staging.spNamed = m.staging.spNamed[:i]
			return
		}
	}
}

func (t *table) writeSpec() (recordrelations.WriteSpec, bool) {
	if t.m == nil || t.m.staging == nil {
		return recordrelations.WriteSpec{}, false
	}
	byAlias := t.m.staging.specs[strings.ToLower(t.alias)]
	if len(byAlias) == 0 {
		return recordrelations.WriteSpec{}, false
	}
	spec, ok := byAlias[strings.ToLower(t.rel.object.Name)]
	return spec, ok
}

// NotNullError is a row without a value its relation requires.
type NotNullError struct{ Relation, Column string }

func (e *NotNullError) Error() string {
	return "NOT NULL constraint failed: " + e.Relation + "." + e.Column
}

// Insert implements vtab.Updater for writable record relations.
func (t *table) Insert(cols []vtab.Value, rowid *int64) error {
	spec, ok := t.writeSpec()
	if !ok {
		return errors.New("record relation is read-only")
	}
	if t.m.statement == nil {
		return errors.New("record write was not prepared")
	}
	visible := t.rel.catalog.Columns
	if len(cols) < len(visible) {
		return fmt.Errorf("invalid column count for %s", t.rel.object.Name)
	}
	values := make(map[string]any, len(visible))
	writtenCols := make([]string, 0, len(visible))
	named := t.m.staging.written[strings.ToLower(t.rel.object.Name)]
	for i, colName := range visible {
		values[colName] = recordrelations.CloneScalar(cols[i])
		if named[colName] {
			writtenCols = append(writtenCols, colName)
		} else if def, ok := spec.Defaults[colName]; ok {
			values[colName] = recordrelations.CloneScalar(def)
		}
	}
	// Mint host-owned ID if declared.
	var minted any
	if spec.IDColumn != "" {
		if t.m.staging.minter == nil {
			return fmt.Errorf("no ID minter configured for %s.%s", t.rel.object.Name, spec.IDColumn)
		}
		idVal, err := t.m.staging.minter(t.m.statement, t.rel.object.Name, spec.IDColumn)
		if err != nil {
			t.m.failure = err
			return err
		}
		minted = recordrelations.CloneScalar(idVal)
		values[spec.IDColumn] = minted
	}
	// Enforce NOT NULL constraints declared on non-host visible columns.
	for _, col := range t.rel.object.Columns {
		if col.Hidden || !col.Required || spec.IsHostColumn(col.Name) {
			continue
		}
		if values[col.Name] == nil {
			t.m.failure = &NotNullError{Relation: t.rel.object.Name, Column: col.Name}
			return t.m.failure
		}
	}
	// Enforce copy-protection policy before staging.
	if t.m.staging.copyCheck != nil {
		checkVals := make(map[string]any, len(writtenCols))
		for _, c := range writtenCols {
			checkVals[c] = values[c]
		}
		if err := t.m.staging.copyCheck(t.rel.object.Name, writtenCols, checkVals); err != nil {
			t.m.failure = err
			return err
		}
	}
	// Assign staging rowid: use minted int64 when IDColumn is INTEGER, else monotonic staging ID.
	var rid int64
	if intID, ok := minted.(int64); ok && intID > 0 {
		rid = intID
	} else {
		t.m.staging.nextRowID++
		rid = t.m.staging.nextRowID
	}
	if rowid != nil {
		*rowid = rid
	}
	t.stage(rid, recordrelations.WriteRequest{Op: recordrelations.RequestInsert, ID: minted, Columns: writtenCols, Values: values}, spec)
	return nil
}

// Update implements vtab.Updater for writable record relations.
func (t *table) Update(oldRowid int64, cols []vtab.Value, newRowid *int64) error {
	spec, ok := t.writeSpec()
	if !ok {
		return errors.New("record relation is read-only")
	}
	if t.m.statement == nil {
		return errors.New("record write was not prepared")
	}
	visible := t.rel.catalog.Columns
	if len(cols) < len(visible) {
		return fmt.Errorf("invalid column count for %s", t.rel.object.Name)
	}
	before, ok := t.currentRowValues(oldRowid)
	if !ok {
		return fmt.Errorf("row %d not found in %s", oldRowid, t.rel.object.Name)
	}
	after := make(map[string]any, len(visible))
	changedCols := make([]string, 0, len(visible))
	for i, colName := range visible {
		v := recordrelations.CloneScalar(cols[i])
		after[colName] = v
		if !recordrelations.SameScalar(before[colName], v) {
			if spec.IsHostColumn(colName) {
				return fmt.Errorf("host-owned column %s.%s cannot be updated", t.rel.object.Name, colName)
			}
			changedCols = append(changedCols, colName)
		}
	}
	// Enforce NOT NULL constraints on non-host visible columns.
	for _, col := range t.rel.object.Columns {
		if col.Hidden || !col.Required || spec.IsHostColumn(col.Name) {
			continue
		}
		if after[col.Name] == nil {
			t.m.failure = &NotNullError{Relation: t.rel.object.Name, Column: col.Name}
			return t.m.failure
		}
	}
	if len(changedCols) > 0 && t.m.staging.copyCheck != nil {
		checkVals := make(map[string]any, len(changedCols))
		for _, c := range changedCols {
			checkVals[c] = after[c]
		}
		if err := t.m.staging.copyCheck(t.rel.object.Name, changedCols, checkVals); err != nil {
			t.m.failure = err
			return err
		}
	}
	if newRowid != nil {
		*newRowid = oldRowid
	}
	// A row this transaction already inserted or updated keeps one request.
	for i := range t.m.staging.mutations {
		mut := &t.m.staging.mutations[i]
		if mut.on(t, oldRowid) && mut.Op != recordrelations.RequestDelete {
			mut.Values = after
			for _, c := range changedCols {
				if !slices.Contains(mut.Columns, c) {
					mut.Columns = append(mut.Columns, c)
				}
			}
			return nil
		}
	}
	t.stage(oldRowid, recordrelations.WriteRequest{Op: recordrelations.RequestUpdate, Columns: changedCols, Values: after, Before: before}, spec)
	return nil
}

// Delete implements vtab.Updater for writable record relations that admit DELETE.
func (t *table) Delete(oldRowid int64) error {
	spec, ok := t.writeSpec()
	if !ok {
		return errors.New("record relation is read-only")
	}
	if !spec.AllowsForm(recordrelations.WriteFormDelete) {
		return fmt.Errorf("delete refused on %s", t.rel.object.Name)
	}
	before, ok := t.currentRowValues(oldRowid)
	if !ok {
		return fmt.Errorf("row %d not found in %s", oldRowid, t.rel.object.Name)
	}
	// If deleting a row inserted earlier in this same transaction, simply drop it.
	for i := range t.m.staging.mutations {
		mut := t.m.staging.mutations[i]
		if mut.on(t, oldRowid) && mut.Op == recordrelations.RequestInsert {
			t.m.staging.mutations = slices.Delete(t.m.staging.mutations, i, i+1)
			return nil
		}
	}
	t.stage(oldRowid, recordrelations.WriteRequest{Op: recordrelations.RequestDelete, Before: before}, spec)
	return nil
}

func (t *table) stage(rowID int64, r recordrelations.WriteRequest, spec recordrelations.WriteSpec) {
	r.Relation, r.Service, r.Settles, r.Effect = recordrelations.Name(t.rel.object.Name), spec.Service, spec.Settles, spec.Effect
	t.m.staging.mutations = append(t.m.staging.mutations, stagedRow{alias: t.alias, rowID: rowID, WriteRequest: r})
}

func (t *table) currentRowValues(rowID int64) (map[string]any, bool) {
	visible := t.rel.catalog.Columns
	// Check staged mutations first (latest wins).
	for i := len(t.m.staging.mutations) - 1; i >= 0; i-- {
		mut := t.m.staging.mutations[i]
		if mut.on(t, rowID) {
			if mut.Op == recordrelations.RequestDelete {
				return nil, false
			}
			return recordrelations.CloneRow(mut.Values), true
		}
	}
	// Fall back to base row captured during cursor scan.
	key := stagedRowKey{alias: t.alias, relation: t.rel.object.Name, rowID: rowID}
	vals, ok := t.m.staging.baseRows[key]
	if !ok || len(vals) != len(visible) {
		return nil, false
	}
	out := make(map[string]any, len(visible))
	for i, c := range visible {
		out[c] = recordrelations.CloneScalar(vals[i])
	}
	return out, true
}

// overlayStagedRows merges base rows from the backing reader with the current
// transaction's staged inserts, updates, and deletes for (t.alias, t.rel.object.Name).
func (t *table) overlayStagedRows(base []recordrelations.ReadRow) ([]recordrelations.ReadRow, []int64) {
	spec, writable := t.writeSpec()
	visible := t.rel.catalog.Columns
	if !writable {
		rowIDs := make([]int64, len(base))
		for i := range base {
			rowIDs[i] = int64(i + 1)
		}
		return base, rowIDs
	}

	var rows []recordrelations.ReadRow
	var rowIDs []int64
	if !spec.ReadBackStagedOnly {
		rows = make([]recordrelations.ReadRow, 0, len(base))
		rowIDs = make([]int64, 0, len(base))
		for _, r := range base {
			rid := t.stableBaseRowID(spec, r.Values)
			key := stagedRowKey{alias: t.alias, relation: t.rel.object.Name, rowID: rid}
			if _, exists := t.m.staging.baseRows[key]; !exists {
				t.m.staging.baseRows[key] = copyAnySlice(r.Values)
			}
			rows = append(rows, recordrelations.ReadRow{
				Values:    copyAnySlice(r.Values),
				Untrusted: r.Untrusted,
			})
			rowIDs = append(rowIDs, rid)
		}
	}

	// Overlay staged mutations for this (alias, relation).
	for _, mut := range t.m.staging.mutations {
		if mut.alias != t.alias || string(mut.Relation) != t.rel.object.Name {
			continue
		}
		switch mut.Op {
		case recordrelations.RequestInsert:
			vals := make([]any, len(visible))
			for i, c := range visible {
				vals[i] = recordrelations.CloneScalar(mut.Values[c])
			}
			rows = append(rows, recordrelations.ReadRow{Values: vals})
			rowIDs = append(rowIDs, mut.rowID)
		case recordrelations.RequestUpdate:
			for i, rid := range rowIDs {
				if rid == mut.rowID {
					vals := make([]any, len(visible))
					for j, c := range visible {
						vals[j] = recordrelations.CloneScalar(mut.Values[c])
					}
					rows[i].Values = vals
					break
				}
			}
		case recordrelations.RequestDelete:
			for i, rid := range rowIDs {
				if rid == mut.rowID {
					rows = slices.Delete(rows, i, i+1)
					rowIDs = slices.Delete(rowIDs, i, i+1)
					break
				}
			}
		}
	}
	return rows, rowIDs
}

func (t *table) stableBaseRowID(spec recordrelations.WriteSpec, values []any) int64 {
	var idKey string
	if spec.IDColumn != "" {
		if pos := t.rel.object.Position(spec.IDColumn); pos >= 0 && pos < len(values) && values[pos] != nil {
			if intID, ok := values[pos].(int64); ok && intID > 0 && intID < baseRowIDBase {
				return intID
			}
			var b strings.Builder
			writeTypedKeyValue(&b, values[pos])
			idKey = b.String()
		}
	}
	if idKey == "" {
		var b strings.Builder
		b.WriteString("ROW:")
		b.WriteString(strconv.Itoa(len(values)))
		b.WriteByte(';')
		for _, v := range values {
			writeTypedKeyValue(&b, v)
		}
		idKey = b.String()
	}
	ik := stagedIdentityKey{alias: t.alias, relation: t.rel.object.Name, key: idKey}
	if rid, exists := t.m.staging.rowIdentity[ik]; exists {
		return rid
	}
	t.m.staging.nextBaseRowID++
	rid := t.m.staging.nextBaseRowID
	t.m.staging.rowIdentity[ik] = rid
	return rid
}

func writeTypedKeyValue(b *strings.Builder, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteString("N;")
	case int64:
		b.WriteString("I:")
		b.WriteString(strconv.FormatInt(x, 10))
		b.WriteByte(';')
	case float64:
		b.WriteString("F:")
		b.WriteString(strconv.FormatUint(math.Float64bits(x), 16))
		b.WriteByte(';')
	case string:
		b.WriteString("S:")
		b.WriteString(strconv.Itoa(len(x)))
		b.WriteByte(':')
		b.WriteString(x)
		b.WriteByte(';')
	case []byte:
		b.WriteString("B:")
		b.WriteString(strconv.Itoa(len(x)))
		b.WriteByte(':')
		b.Write(x)
		b.WriteByte(';')
	default:
		s := fmt.Sprintf("%T=%v", x, x)
		b.WriteString("O:")
		b.WriteString(strconv.Itoa(len(s)))
		b.WriteByte(':')
		b.WriteString(s)
		b.WriteByte(';')
	}
}

func copyAnySlice(in []any) []any {
	if in == nil {
		return nil
	}
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = recordrelations.CloneScalar(v)
	}
	return out
}

func cloneStaged(in []stagedRow) []stagedRow {
	out := make([]stagedRow, len(in))
	for i, r := range in {
		out[i] = stagedRow{alias: r.alias, rowID: r.rowID, WriteRequest: r.Clone()}
	}
	return out
}

func cloneBaseRows(in map[stagedRowKey][]any) map[stagedRowKey][]any {
	out := make(map[stagedRowKey][]any, len(in))
	for k, v := range in {
		out[k] = copyAnySlice(v)
	}
	return out
}

var _ vtab.Updater = (*table)(nil)
