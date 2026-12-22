package recordsql

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite/vtab"
)

type stagedRecordWrite struct {
	alias string
	write recordrelations.CommittedWrite
}

var (
	_ vtab.Updater       = (*table)(nil)
	_ vtab.Transactional = (*table)(nil)
)

// BindWriters attaches the host write dispatcher for one schema alias.
func (m *Module) BindWriters(alias string, w recordrelations.Writers) {
	if m != nil && w != nil {
		m.writers[alias] = w
	}
}

// SetWriteEnvelope pins the invocation's execution context and session mode
// for record write authorization.
func (m *Module) SetWriteEnvelope(wctx recordrelations.WriteContext, mode recordrelations.WriteMode) {
	if m == nil {
		return
	}
	m.writeCtx = wctx
	m.writeMode = mode
}

// SetStatementTokens records the current statement's SQL tokens so Insert and
// Update can distinguish INSERT ... SELECT from INSERT ... VALUES and inspect
// explicitly named target columns (including host columns set to NULL).
func (m *Module) SetStatementTokens(toks []string) {
	if m == nil {
		return
	}
	m.stmtTokens = toks
}

// SettleInvocationEnd applies every committed invocation_end write once at
// invocation end.
func (m *Module) SettleInvocationEnd(ctx context.Context) error {
	if m == nil || len(m.pendingEnd) == 0 {
		return nil
	}
	pending := m.pendingEnd
	m.pendingEnd = nil
	for _, item := range pending {
		w := m.writers[item.alias]
		if w == nil {
			return recordrelations.ErrNoWriter
		}
		if err := w.Apply(ctx, item.write); err != nil {
			m.failure = err
			return err
		}
	}
	return nil
}

func (t *table) Begin() error {
	t.m.inTx = true
	return nil
}

func (t *table) Sync() error { return nil }

func (t *table) Commit() error {
	t.m.inTx = false
	staged := t.m.staged
	t.m.staged = nil
	ctx := t.m.statement
	if ctx == nil {
		ctx = context.Background()
	}
	for _, item := range staged {
		if item.write.Settles == recordrelations.SettleInvocationEnd {
			t.m.pendingEnd = append(t.m.pendingEnd, item)
			continue
		}
		w := t.m.writers[item.alias]
		if w == nil {
			t.m.failure = recordrelations.ErrNoWriter
			return recordrelations.ErrNoWriter
		}
		if err := w.Apply(ctx, item.write); err != nil {
			t.m.failure = err
			return err
		}
	}
	return nil
}

func (t *table) Rollback() error {
	t.m.inTx = false
	t.m.staged = nil
	return nil
}

func (t *table) Savepoint(int) error  { return nil }
func (t *table) Release(int) error    { return nil }
func (t *table) RollbackTo(int) error { t.m.staged = nil; return nil }

func (t *table) Insert(cols []vtab.Value, rowid *int64) error {
	form := recordrelations.WriteFormInsert
	if isInsertSelect(t.m.stmtTokens) {
		form = recordrelations.WriteFormInsertSelect
	}
	return t.stageWrite(form, cols, nil, rowid)
}

func (t *table) Update(oldRowid int64, cols []vtab.Value, newRowid *int64) error {
	target := t.rowForRowid(oldRowid)
	return t.stageWrite(recordrelations.WriteFormUpdate, cols, target, newRowid)
}

func (t *table) Delete(oldRowid int64) error {
	target := t.rowForRowid(oldRowid)
	return t.stageWrite(recordrelations.WriteFormDelete, nil, target, nil)
}

func (t *table) stageWrite(form recordrelations.WriteFormKind, cols []vtab.Value, targetRow map[string]any, rowid *int64) error {
	reach := t.m.reach[t.alias]
	if reach == nil {
		err := &recordrelations.WriteError{Reason: recordrelations.ReasonWithheldKind, Relation: t.rel.catalog.Name, Form: form, Context: t.m.writeCtx}
		t.m.failure = err
		return err
	}
	values := map[string]any{}
	var namedCols []string
	if form == recordrelations.WriteFormInsert || form == recordrelations.WriteFormInsertSelect {
		explicit := parseInsertColumns(t.m.stmtTokens)
		for i, colName := range t.rel.catalog.Columns {
			var v any
			if i < len(cols) {
				v = copyVtabValue(cols[i])
			}
			if len(explicit) > 0 {
				if containsFold(explicit, colName) {
					namedCols = append(namedCols, colName)
					values[colName] = v
				}
			} else if v != nil {
				namedCols = append(namedCols, colName)
				values[colName] = v
			}
		}
		if targetRow == nil {
			targetRow = map[string]any{}
			for _, idCol := range []string{"session_id", "worker_id", "leg_id"} {
				if v, ok := values[idCol]; ok {
					targetRow[idCol] = v
				}
			}
		}
	} else if form == recordrelations.WriteFormUpdate {
		explicit := parseUpdateColumns(t.m.stmtTokens)
		for i, colName := range t.rel.catalog.Columns {
			if containsFold(explicit, colName) {
				namedCols = append(namedCols, colName)
				if i < len(cols) {
					values[colName] = copyVtabValue(cols[i])
				}
			}
		}
	}

	dec := reach.AuthorizeWrite(t.rel.catalog, recordrelations.WriteRequest{
		Form:      form,
		Columns:   namedCols,
		TargetRow: targetRow,
		Context:   t.m.writeCtx,
		Mode:      t.m.writeMode,
	})
	if !dec.Allowed {
		t.m.failure = dec.Refusal
		return dec.Refusal
	}
	w := recordrelations.CommittedWrite{
		Relation:  t.rel.catalog.Name,
		Form:      form,
		OwnerRole: dec.OwnerRole,
		Topology:  reach.Topology,
		Values:    values,
		TargetRow: targetRow,
		Settles:   dec.Settles,
		Service:   dec.Service,
		Effect:    dec.Effect,
	}
	t.m.staged = append(t.m.staged, stagedRecordWrite{alias: t.alias, write: w})
	if !t.m.inTx {
		if err := t.Commit(); err != nil {
			return err
		}
	}
	if rowid != nil && *rowid == 0 {
		*rowid = int64(len(t.m.staged) + 1)
	}
	return nil
}

func (t *table) rowForRowid(rowid int64) map[string]any {
	if rowid < 1 {
		return nil
	}
	key := readCacheKey(t.alias, t.rel.object.Name, nil)
	rows, ok := t.m.reads[key]
	if !ok || int(rowid-1) >= len(rows) {
		return nil
	}
	row := rows[rowid-1]
	out := map[string]any{}
	for i, colName := range t.rel.catalog.Columns {
		if i < len(row) {
			out[colName] = row[i]
		}
	}
	return out
}

func copyVtabValue(v vtab.Value) any {
	if b, ok := v.([]byte); ok {
		cp := make([]byte, len(b))
		copy(cp, b)
		return cp
	}
	return v
}

func isInsertSelect(toks []string) bool {
	if len(toks) == 0 || !strings.EqualFold(toks[0], "INSERT") {
		return false
	}
	depth := 0
	for _, tok := range toks[1:] {
		switch tok {
		case "(":
			depth++
		case ")":
			depth--
		default:
			if depth == 0 && strings.EqualFold(tok, "SELECT") {
				return true
			}
		}
	}
	return false
}

func parseInsertColumns(toks []string) []string {
	// INSERT INTO [db.]table (col1, col2, ...) VALUES|SELECT ...
	i := 0
	for i < len(toks) && !strings.EqualFold(toks[i], "INTO") {
		i++
	}
	i++ // skip INTO
	if i >= len(toks) {
		return nil
	}
	i++ // skip table or db
	if i < len(toks) && toks[i] == "." {
		i += 2 // skip .table
	}
	if i >= len(toks) || toks[i] != "(" {
		return nil
	}
	i++
	var cols []string
	for i < len(toks) && toks[i] != ")" {
		if toks[i] != "," {
			cols = append(cols, trimIdent(toks[i]))
		}
		i++
	}
	return cols
}

func parseUpdateColumns(toks []string) []string {
	// UPDATE [db.]table SET col1 = ..., col2 = ... [WHERE ...]
	i := 0
	for i < len(toks) && !strings.EqualFold(toks[i], "SET") {
		i++
	}
	i++ // skip SET
	var cols []string
	depth := 0
	expectCol := true
	for i < len(toks) {
		tok := toks[i]
		switch {
		case tok == "(":
			depth++
		case tok == ")":
			depth--
		case depth == 0 && (strings.EqualFold(tok, "WHERE") || strings.EqualFold(tok, "RETURNING") || tok == ";"):
			return cols
		case depth == 0 && tok == ",":
			expectCol = true
		case depth == 0 && expectCol:
			cols = append(cols, trimIdent(tok))
			expectCol = false
		}
		i++
	}
	return cols
}

func trimIdent(tok string) string {
	return strings.Trim(tok, "`\"[]")
}

func containsFold(list []string, target string) bool {
	for _, item := range list {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}
