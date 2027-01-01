package recordsql

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"modernc.org/sqlite/vtab"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// stagedRow is one request with the row identity SQLite knows it by.
type stagedRow struct {
	alias string
	rowID int64
	form  recordrelations.WriteFormKind
	// fromSaved says that a statement that wrote the row had read saved rows of
	// its relation, so its text may be theirs.
	fromSaved bool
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
	writable      map[string]map[string]recordrelations.Relation // alias -> folded relation
	host          WriteHost
	statement     StatementWrite
	minter        IDMinter
	copyCheck     CopyCheck
	nextBaseRowID int64
	nextRowID     int64
	mutations     []stagedRow
	baseRows      map[stagedRowKey][]any      // rowids read from backing store during this tx
	rowIdentity   map[stagedIdentityKey]int64 // stable typed row identity -> base rowid
	stmtSnap      *stagedSnapshot             // statement-level rollback snapshot
	stmtRows      int                         // rows the running statement wrote
	spNamed       []stagedSnapshot            // named savepoints
}

// WriteHost holds the facts about the call that every row is authorized with.
type WriteHost struct {
	Context recordrelations.WriteContext
	Mode    recordrelations.WriteMode
}

// StatementWrite is what a statement's text says about its write.
type StatementWrite struct {
	Form recordrelations.WriteFormKind
	// Columns are the columns it names, by relation. They tell an explicit NULL
	// from a column the statement left out.
	Columns map[string]map[string]bool
	// Untrusted says that the call has already read text this app did not author.
	Untrusted bool
}

const (
	baseRowIDBase   int64 = 1 << 30
	stagedRowIDBase int64 = 1 << 40
)

func newStagingState() *stagingState {
	return &stagingState{
		writable:      map[string]map[string]recordrelations.Relation{},
		nextBaseRowID: baseRowIDBase,
		nextRowID:     stagedRowIDBase,
		baseRows:      map[stagedRowKey][]any{},
		rowIdentity:   map[stagedIdentityKey]int64{},
	}
}

// BindWritable makes relations writable under one schema alias. The alias's
// Reach authorizes each row.
func (m *Module) BindWritable(alias string, relations map[string]recordrelations.Relation, host WriteHost) {
	if m.staging == nil {
		m.staging = newStagingState()
	}
	alias = strings.ToLower(alias)
	if len(relations) == 0 {
		delete(m.staging.writable, alias)
		return
	}
	m.staging.writable[alias], m.staging.host = relations, host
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

// SetStatement describes the write that runs next.
func (m *Module) SetStatement(w StatementWrite) { m.staging.statement = w }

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
	m.staging.stmtRows = 0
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

// StatementRows is how many rows the last statement wrote. A row that already
// held the values counts.
func (m *Module) StatementRows() int { return m.staging.stmtRows }

// StatementInserts returns the rowids of the rows the running statement staged.
func (m *Module) StatementInserts() []string {
	var out []string
	for _, r := range m.staging.mutations[len(m.staging.stmtSnap.mutations):] {
		if r.Op == recordrelations.RequestInsert {
			out = append(out, strconv.FormatInt(r.rowID, 10))
		}
	}
	return out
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

func (t *table) writable() (recordrelations.Relation, bool) {
	if t.m == nil || t.m.staging == nil {
		return recordrelations.Relation{}, false
	}
	rel, ok := t.m.staging.writable[strings.ToLower(t.alias)][strings.ToLower(t.rel.object.Name)]
	return rel, ok
}

// beginRow returns the relation a statement writes and the columns it names.
func (t *table) beginRow() (recordrelations.Relation, []string, error) {
	rel, ok := t.writable()
	if !ok {
		return rel, nil, t.fault("record relation is read-only")
	}
	if t.m.statement == nil {
		return rel, nil, t.fault("record write was not prepared")
	}
	t.m.staging.stmtRows++
	named := t.m.staging.statement.Columns[strings.ToLower(t.rel.object.Name)]
	var cols []string
	for _, col := range t.rel.catalog.Columns {
		if named[col] {
			cols = append(cols, col)
		}
	}
	return rel, cols, nil
}

// refuse keeps a typed error that SQLite would reduce to text.
func (t *table) refuse(err error) error {
	t.m.failure = err
	return err
}

// fault reports a write that the host could not stage, through no value of it.
func (t *table) fault(what string) error {
	return t.refuse(&recordrelations.HostFaultError{Relation: t.rel.object.Name, What: what})
}

// authorize decides one row with its values. No row is staged without it.
func (t *table) authorize(rel recordrelations.Relation, a recordrelations.WriteAttempt) (recordrelations.WriteDecision, error) {
	a.Context, a.Mode = t.m.staging.host.Context, t.m.staging.host.Mode
	var reach recordrelations.Reach
	if bound, limited := t.m.reach[t.alias]; limited {
		reach = *bound.Reach
	}
	dec := reach.AuthorizeWrite(rel, a)
	if !dec.Allowed {
		return dec, t.refuse(dec.Refusal)
	}
	return dec, nil
}

// checkRequired enforces NOT NULL on the columns this agent writes and names the
// column that has no value. Columns in op.HostDefaults may be omitted on insert
// so the service alone supplies their defaults; an explicit NULL is still
// refused. An update answers only for the columns that it sets.
func (t *table) checkRequired(rel recordrelations.Relation, dec recordrelations.WriteDecision, row recordrelations.WriteAttempt, position int) error {
	insert := row.Form == recordrelations.WriteFormInsert || row.Form == recordrelations.WriteFormInsertSelect
	for _, col := range t.rel.object.Columns {
		if col.Hidden || !col.Required || rel.Write.IsHostColumn(col.Name) || dec.HostFills(col.Name) || row.Values[col.Name] != nil {
			continue
		}
		written := slices.Contains(row.Columns, col.Name)
		if !written && (!insert || slices.Contains(dec.Operation.HostDefaults, col.Name)) {
			continue
		}
		return t.refuseValue(rel, position, map[string]any{"field": col.Name, "reason": "value_required"})
	}
	return nil
}

func (t *table) refuseValue(rel recordrelations.Relation, position int, data map[string]any) error {
	return t.refuse(&recordrelations.RequestRefusedError{
		Relation: rel.Name, Position: position, Code: policycode.ToolArgsInvalid, Data: data,
	})
}

// checkValues enforces what the columns an agent writes may hold: whole numbers
// in an integer column, and one of the declared values in a closed one.
func (t *table) checkValues(rel recordrelations.Relation, cols []string, values map[string]any, position int) error {
	for _, col := range cols {
		spec, value := rel.Write.Columns[col], values[col]
		if value == nil {
			continue
		}
		if _, whole := value.(int64); spec.Shape == recordrelations.ShapeInteger && !whole {
			return t.refuseValue(rel, position, map[string]any{"field": col, "reason": "whole_number_required"})
		}
		if len(spec.Values) > 0 && !spec.ContentFree(value) {
			return t.refuseValue(rel, position, map[string]any{
				"field": col, "reason": "value_not_allowed", "database_allowed_values": slices.Clone(spec.Values),
			})
		}
	}
	return nil
}

// checkCopy applies the saved-copy rule to the columns a statement names.
func (t *table) checkCopy(cols []string, values map[string]any) error {
	if t.m.staging.copyCheck == nil || len(cols) == 0 {
		return nil
	}
	written := make(map[string]any, len(cols))
	for _, c := range cols {
		written[c] = values[c]
	}
	if err := t.m.staging.copyCheck(t.rel.object.Name, cols, written); err != nil {
		return t.refuse(err)
	}
	return nil
}

// checkReferences refuses a value that stands for a row the actor cannot read.
func (t *table) checkReferences(rel recordrelations.Relation, cols []string, values map[string]any) error {
	for _, col := range cols {
		ref := rel.Write.Columns[col].References
		if ref == nil || values[col] == nil {
			continue
		}
		found, err := t.m.readsRow(t.m.statement, t.alias, *ref, values[col])
		if err != nil {
			return t.refuse(err)
		}
		if !found {
			return t.refuse(&recordrelations.RequestInvalidError{
				Table: t.rel.object.Name, Reason: string(recordrelations.ReasonReferenceNotFound), RowID: fmt.Sprint(values[col]),
			})
		}
	}
	return nil
}

// Insert implements vtab.Updater for writable record relations.
func (t *table) Insert(cols []vtab.Value, rowid *int64) error {
	rel, named, err := t.beginRow()
	if err != nil {
		return err
	}
	visible := t.rel.catalog.Columns
	if len(cols) < len(visible) {
		return t.fault("invalid column count")
	}
	written := make(map[string]any, len(named))
	for i, col := range visible {
		if slices.Contains(named, col) {
			written[col] = recordrelations.CloneScalar(cols[i])
		}
	}
	attempt := recordrelations.WriteAttempt{Form: t.m.staging.statement.Form, Columns: named, Values: written, TargetRow: written}
	dec, err := t.authorize(rel, attempt)
	if err != nil {
		return err
	}
	op := dec.Operation
	values := make(map[string]any, len(visible))
	for _, col := range visible {
		v, ok := written[col]
		if !ok {
			v = op.Defaults[col]
		}
		values[col] = v
	}
	var minted any
	if op.IDColumn != "" {
		if t.m.staging.minter == nil {
			return t.fault("no ID minter configured for " + op.IDColumn)
		}
		id, err := t.m.staging.minter(t.m.statement, t.rel.object.Name, op.IDColumn)
		if err != nil {
			return t.refuse(err)
		}
		minted = recordrelations.CloneScalar(id)
		values[op.IDColumn] = minted
	}
	attempt.Values = values
	if err := t.checkRequired(rel, dec, attempt, len(t.m.staging.mutations)+1); err != nil {
		return err
	}
	if err := t.checkCopy(named, values); err != nil {
		return err
	}
	if err := t.checkValues(rel, named, values, len(t.m.staging.mutations)+1); err != nil {
		return err
	}
	if err := t.checkReferences(rel, named, values); err != nil {
		return err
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
	r := recordrelations.WriteRequest{Op: recordrelations.RequestInsert, ID: minted, Columns: named, Values: values}
	t.stage(rid, op.Request(recordrelations.Name(t.rel.object.Name), r), t.m.staging.statement.Form)
	return nil
}

// Update implements vtab.Updater for writable record relations.
func (t *table) Update(oldRowid int64, cols []vtab.Value, newRowid *int64) error {
	rel, named, err := t.beginRow()
	if err != nil {
		return err
	}
	visible := t.rel.catalog.Columns
	if len(cols) < len(visible) {
		return t.fault("invalid column count")
	}
	before, index, ok := t.currentRowValues(oldRowid)
	if !ok {
		return t.fault(fmt.Sprintf("row %d not found", oldRowid))
	}
	after := make(map[string]any, len(visible))
	var changed []string
	for i, col := range visible {
		after[col] = recordrelations.CloneScalar(cols[i])
		if !recordrelations.SameScalar(before[col], after[col]) {
			changed = append(changed, col)
		}
	}
	mutations := t.m.staging.mutations
	attempt := recordrelations.WriteAttempt{Form: recordrelations.WriteFormUpdate, Columns: named, Values: after, Before: before, TargetRow: before}
	if index < len(mutations) {
		attempt = mutations[index].amend(named, after)
	}
	dec, err := t.authorize(rel, attempt)
	if err != nil {
		return err
	}
	op := dec.Operation
	if err := t.checkRequired(rel, dec, attempt, index+1); err != nil {
		return err
	}
	if err := t.checkCopy(changed, after); err != nil {
		return err
	}
	if err := t.checkValues(rel, changed, after, index+1); err != nil {
		return err
	}
	if err := t.checkReferences(rel, changed, after); err != nil {
		return err
	}
	if newRowid != nil {
		*newRowid = oldRowid
	}
	if index < len(mutations) {
		mut := &mutations[index]
		mut.Columns, mut.Values = attempt.Columns, after
		mut.Copied = mut.Copied || t.mayCopy()
		mut.fromSaved = mut.fromSaved || t.m.ReadSavedRows(t.rel.object.Name)
		mut.WriteRequest = op.Request(recordrelations.Name(t.rel.object.Name), mut.WriteRequest)
		return nil
	}
	r := recordrelations.WriteRequest{Op: recordrelations.RequestUpdate, Columns: named, Values: after, Before: before}
	t.stage(oldRowid, op.Request(recordrelations.Name(t.rel.object.Name), r), recordrelations.WriteFormUpdate)
	return nil
}

// amend keeps the row's original form and every column the statements set,
// including a NULL assigned to a previously omitted column.
func (r stagedRow) amend(named []string, after map[string]any) recordrelations.WriteAttempt {
	merged := slices.Clone(r.Columns)
	for _, c := range named {
		if !slices.Contains(merged, c) {
			merged = append(merged, c)
		}
	}
	target := r.Before
	if r.Op == recordrelations.RequestInsert {
		target = make(map[string]any, len(merged))
		for _, c := range merged {
			target[c] = after[c]
		}
	}
	return recordrelations.WriteAttempt{Form: r.form, Columns: merged, Values: after, Before: r.Before, TargetRow: target}
}

// Delete implements vtab.Updater for writable record relations that admit DELETE.
func (t *table) Delete(oldRowid int64) error {
	rel, _, err := t.beginRow()
	if err != nil {
		return err
	}
	before, index, ok := t.currentRowValues(oldRowid)
	if !ok {
		return t.fault(fmt.Sprintf("row %d not found", oldRowid))
	}
	// A deletion takes the place of what this transaction did to the row before:
	// an inserted row was never there, and a changed one goes as it was saved.
	mutations := t.m.staging.mutations
	changed := index < len(mutations)
	if changed {
		if mutations[index].Op == recordrelations.RequestInsert {
			t.m.staging.mutations = slices.Delete(mutations, index, index+1)
			return nil
		}
		before = recordrelations.CloneRow(mutations[index].Before)
	}
	dec, err := t.authorize(rel, recordrelations.WriteAttempt{Form: recordrelations.WriteFormDelete, Values: before, Before: before, TargetRow: before})
	if err != nil {
		return err
	}
	op := dec.Operation
	if changed {
		t.m.staging.mutations = slices.Delete(mutations, index, index+1)
	}
	t.stage(oldRowid, op.Request(recordrelations.Name(t.rel.object.Name), recordrelations.WriteRequest{Op: recordrelations.RequestDelete, Before: before}), recordrelations.WriteFormDelete)
	return nil
}

// mayCopy reports whether the statement can hold text that is not the agent's,
// because this call read text that this app did not author.
func (t *table) mayCopy() bool {
	return t.m.untrusted || t.m.staging.statement.Untrusted
}

func (t *table) stage(rowID int64, r recordrelations.WriteRequest, form recordrelations.WriteFormKind) {
	r.Copied = t.mayCopy()
	t.m.staging.mutations = append(t.m.staging.mutations, stagedRow{alias: t.alias, rowID: rowID, form: form, fromSaved: t.m.ReadSavedRows(t.rel.object.Name), WriteRequest: r})
}

// currentRowValues also returns the row's index among the mutations, or
// the next free index for a row that has not been changed yet.
func (t *table) currentRowValues(rowID int64) (map[string]any, int, bool) {
	visible := t.rel.catalog.Columns
	// Check staged mutations first (latest wins).
	for i := len(t.m.staging.mutations) - 1; i >= 0; i-- {
		mut := t.m.staging.mutations[i]
		if mut.on(t, rowID) {
			if mut.Op == recordrelations.RequestDelete {
				return nil, 0, false
			}
			return recordrelations.CloneRow(mut.Values), i, true
		}
	}
	// Fall back to base row captured during cursor scan.
	key := stagedRowKey{alias: t.alias, relation: t.rel.object.Name, rowID: rowID}
	vals, ok := t.m.staging.baseRows[key]
	if !ok || len(vals) != len(visible) {
		return nil, 0, false
	}
	out := make(map[string]any, len(visible))
	for i, c := range visible {
		out[c] = recordrelations.CloneScalar(vals[i])
	}
	return out, len(t.m.staging.mutations), true
}

// overlayStagedRows merges base rows from the backing reader with the current
// transaction's staged inserts, updates, and deletes for (t.alias, t.rel.object.Name).
func (t *table) overlayStagedRows(base []recordrelations.ReadRow) ([]recordrelations.ReadRow, []int64) {
	rel, writable := t.writable()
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
	if !rel.Write.ReadsBackStagedOnly() {
		rows = make([]recordrelations.ReadRow, 0, len(base))
		rowIDs = make([]int64, 0, len(base))
		for _, r := range base {
			rid := t.stableBaseRowID(rel.Write.StableKey(), r.Values)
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
		if mut.fromSaved {
			t.m.savedReadCount[strings.ToLower(t.rel.object.Name)]++
		}
		switch mut.Op {
		case recordrelations.RequestInsert:
			vals := make([]any, len(visible))
			for i, c := range visible {
				vals[i] = recordrelations.CloneScalar(mut.Values[c])
			}
			rows = append(rows, recordrelations.ReadRow{Values: vals, Untrusted: mut.Copied})
			rowIDs = append(rowIDs, mut.rowID)
		case recordrelations.RequestUpdate:
			for i, rid := range rowIDs {
				if rid == mut.rowID {
					vals := make([]any, len(visible))
					for j, c := range visible {
						vals[j] = recordrelations.CloneScalar(mut.Values[c])
					}
					rows[i].Values, rows[i].Untrusted = vals, rows[i].Untrusted || mut.Copied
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

// stableBaseRowID gives a saved row the same rowid in every scan. The relation's
// stable key identifies it, or the whole row where there is none.
func (t *table) stableBaseRowID(key []string, values []any) int64 {
	var identity []any
	for _, col := range key {
		if pos := t.rel.object.Position(col); pos >= 0 && pos < len(values) && values[pos] != nil {
			identity = append(identity, values[pos])
		}
	}
	if len(identity) == 1 && len(key) == 1 {
		if id, ok := identity[0].(int64); ok && id > 0 && id < baseRowIDBase {
			return id
		}
	}
	var b strings.Builder
	if len(key) == 0 || len(identity) != len(key) {
		identity = values
		b.WriteString("ROW:")
		b.WriteString(strconv.Itoa(len(values)))
		b.WriteByte(';')
	}
	for _, v := range identity {
		writeTypedKeyValue(&b, v)
	}
	idKey := b.String()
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
		out[i] = stagedRow{alias: r.alias, rowID: r.rowID, form: r.form, fromSaved: r.fromSaved, WriteRequest: r.Clone()}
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
