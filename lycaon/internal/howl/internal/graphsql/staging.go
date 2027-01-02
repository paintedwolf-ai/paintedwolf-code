package graphsql

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"modernc.org/sqlite/vtab"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
)

// CodeEditOp identifies the mutation kind staged on a writable code table.
type CodeEditOp string

const (
	CodeEditInsert CodeEditOp = "insert"
	CodeEditUpdate CodeEditOp = "update"
	CodeEditDelete CodeEditOp = "delete"
)

// CodeEdit is one validated, staged code-table mutation awaiting commit.
type CodeEdit struct {
	Alias       string
	Table       string
	Op          CodeEditOp
	Columns     []string
	Path        string
	Line        int64
	ID          string
	FileVersion string
	OldText     string
	NewText     string
	OldName     string
	NewName     string
	StartByte   int64
	EndByte     int64
	HasSpan     bool
}

// Clone returns a deep copy of e.
func (e CodeEdit) Clone() CodeEdit {
	e.Columns = slices.Clone(e.Columns)
	return e
}

// StatementWrite describes the code-table write statement currently executing.
type StatementWrite struct {
	Form    admit.CodeWriteForm
	Columns map[string]map[string]bool
}

type stagedCodeEdit struct {
	rowID int64
	edit  CodeEdit
}

type codeRowKey struct {
	alias string
	table string
	rowID int64
}

type codeIdentityKey struct {
	alias string
	table string
	key   string
}

type codeStagingSnapshot struct {
	name     string
	edits    []stagedCodeEdit
	baseRows map[codeRowKey][]any
}

const (
	codeBaseRowIDBase   int64 = 1 << 30
	codeStagedRowIDBase int64 = 1 << 40
)

type codeStagingState struct {
	writable      map[string]map[string]admit.CodeWriteSpec // alias -> folded table
	statement     StatementWrite
	nextBaseRowID int64
	nextRowID     int64
	edits         []stagedCodeEdit
	baseRows      map[codeRowKey][]any
	rowIdentity   map[codeIdentityKey]int64
	stmtSnap      *codeStagingSnapshot
	stmtRows      int
	stmtRenames   map[string]int // new_name -> count within current statement
	spNamed       []codeStagingSnapshot
}

func newCodeStagingState() *codeStagingState {
	return &codeStagingState{
		writable:      map[string]map[string]admit.CodeWriteSpec{},
		nextBaseRowID: codeBaseRowIDBase,
		nextRowID:     codeStagedRowIDBase,
		baseRows:      map[codeRowKey][]any{},
		rowIdentity:   map[codeIdentityKey]int64{},
	}
}

// BindWritable enables writable code tables under alias. Passing an empty map
// leaves all code tables read-only under that alias.
func (m *Module) BindWritable(alias string, specs map[string]admit.CodeWriteSpec) {
	if m.staging == nil {
		m.staging = newCodeStagingState()
	}
	alias = strings.ToLower(alias)
	if len(specs) == 0 {
		delete(m.staging.writable, alias)
		return
	}
	copied := make(map[string]admit.CodeWriteSpec, len(specs))
	for k, v := range specs {
		copied[admit.Fold(k)] = v
	}
	m.staging.writable[alias] = copied
}

// SetStatement describes the code-table write statement that runs next.
func (m *Module) SetStatement(w StatementWrite) {
	if m.staging == nil {
		return
	}
	m.staging.statement = w
}

// BeginStatementWrite snapshots staged code edits before executing a DML
// statement so a mid-statement failure inside an explicit transaction rolls
// back only that statement while preserving earlier statements and savepoints.
func (m *Module) BeginStatementWrite() {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.stmtRows = 0
	m.staging.stmtRenames = map[string]int{}
	m.staging.stmtSnap = &codeStagingSnapshot{
		edits:    cloneStagedCodeEdits(m.staging.edits),
		baseRows: cloneCodeBaseRows(m.staging.baseRows),
	}
}

// RollbackStatementWrite restores staged code edits to the snapshot taken by
// BeginStatementWrite.
func (m *Module) RollbackStatementWrite() {
	if m == nil || m.staging == nil || m.staging.stmtSnap == nil {
		return
	}
	snap := m.staging.stmtSnap
	m.staging.edits = cloneStagedCodeEdits(snap.edits)
	m.staging.baseRows = cloneCodeBaseRows(snap.baseRows)
	m.staging.stmtSnap = nil
	m.staging.stmtRenames = nil
}

// CommitStatementWrite clears the statement-level snapshot after a DML
// statement succeeds.
func (m *Module) CommitStatementWrite() {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.stmtSnap = nil
	m.staging.stmtRenames = nil
}

// StatementRows reports how many rows the last code-table DML statement wrote.
func (m *Module) StatementRows() int {
	if m == nil || m.staging == nil {
		return 0
	}
	return m.staging.stmtRows
}

// PushSavepoint records a named savepoint snapshot across all staged code edits.
func (m *Module) PushSavepoint(name string) {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.spNamed = append(m.staging.spNamed, codeStagingSnapshot{
		name:     strings.ToLower(name),
		edits:    cloneStagedCodeEdits(m.staging.edits),
		baseRows: cloneCodeBaseRows(m.staging.baseRows),
	})
}

// RollbackSavepoint restores staged code edits to the named savepoint while
// keeping the savepoint itself active (matching SQLite ROLLBACK TO semantics).
func (m *Module) RollbackSavepoint(name string) {
	if m == nil || m.staging == nil {
		return
	}
	target := strings.ToLower(name)
	for i := len(m.staging.spNamed) - 1; i >= 0; i-- {
		if m.staging.spNamed[i].name == target {
			snap := m.staging.spNamed[i]
			m.staging.edits = cloneStagedCodeEdits(snap.edits)
			m.staging.baseRows = cloneCodeBaseRows(snap.baseRows)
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

// DiscardStaged clears all staged code edits, savepoints, and base-row
// snapshots for the open transaction.
func (m *Module) DiscardStaged() {
	if m == nil || m.staging == nil {
		return
	}
	m.staging.edits = nil
	m.staging.baseRows = map[codeRowKey][]any{}
	m.staging.rowIdentity = map[codeIdentityKey]int64{}
	m.staging.stmtSnap = nil
	m.staging.stmtRenames = nil
	m.staging.spNamed = nil
	m.staging.stmtRows = 0
}

// StagedEdits returns a copy of the current transaction's staged code edits in
// the order their statements ran.
func (m *Module) StagedEdits() []CodeEdit {
	if m == nil || m.staging == nil || len(m.staging.edits) == 0 {
		return nil
	}
	out := make([]CodeEdit, len(m.staging.edits))
	for i, s := range m.staging.edits {
		out[i] = s.edit.Clone()
	}
	return out
}

// HasStagedEdits reports whether the current transaction holds any staged code
// edits.
func (m *Module) HasStagedEdits() bool {
	return m != nil && m.staging != nil && len(m.staging.edits) > 0
}

func (m *Module) isWritable(alias, tableName string) (admit.CodeWriteSpec, bool) {
	if m == nil || m.staging == nil {
		return admit.CodeWriteSpec{}, false
	}
	spec, ok := m.staging.writable[strings.ToLower(alias)][admit.Fold(tableName)]
	return spec, ok
}

func (s *codeStagingState) stableBaseRowID(alias, tableName, key string) int64 {
	ik := codeIdentityKey{alias: strings.ToLower(alias), table: admit.Fold(tableName), key: key}
	if rid, ok := s.rowIdentity[ik]; ok {
		return rid
	}
	s.nextBaseRowID++
	rid := s.nextBaseRowID
	s.rowIdentity[ik] = rid
	return rid
}

func (s *codeStagingState) recordBaseRow(alias, tableName string, rowID int64, vals []any) {
	key := codeRowKey{alias: strings.ToLower(alias), table: admit.Fold(tableName), rowID: rowID}
	if _, exists := s.baseRows[key]; !exists {
		s.baseRows[key] = cloneAnySlice(vals)
	}
}

func (s *codeStagingState) updateBaseRowCol(alias, tableName string, rowID int64, col int, val any) {
	key := codeRowKey{alias: strings.ToLower(alias), table: admit.Fold(tableName), rowID: rowID}
	if row, exists := s.baseRows[key]; exists && col >= 0 && col < len(row) && row[col] == nil {
		row[col] = cloneScalar(val)
	}
}

func (t *table) writable() (admit.CodeWriteSpec, bool) {
	return t.m.isWritable(t.key.alias, t.key.name)
}

func (t *table) refuse(err error) error {
	t.m.recordFailure(err)
	return err
}

func (t *table) beginRow() (admit.CodeWriteSpec, []string, error) {
	spec, ok := t.writable()
	if !ok {
		return spec, nil, t.refuse(admit.DerivedTableRefusal(t.key.alias, t.key.name, admit.CodeRowPlace{}))
	}
	if t.m.statement == nil {
		return spec, nil, t.refuse(admit.InvalidCodeValueRefusal(t.key.name, "", "code write was not prepared"))
	}
	t.m.staging.stmtRows++
	named := t.m.staging.statement.Columns[admit.Fold(t.key.name)]
	var cols []string
	for _, col := range t.obj.Columns {
		if named[col.Name] {
			cols = append(cols, col.Name)
		}
	}
	return spec, cols, nil
}

// Insert implements vtab.Updater for writable code tables (lines, files).
func (t *table) Insert(cols []vtab.Value, rowid *int64) error {
	spec, named, err := t.beginRow()
	if err != nil {
		return err
	}
	if !spec.Insert {
		return t.refuse(admit.InsertUnsupportedRefusal(t.key.name, admit.CodeRowPlace{}))
	}
	if len(cols) < len(t.obj.Columns) {
		return t.refuse(admit.InvalidCodeValueRefusal(t.key.name, "", "invalid column count"))
	}
	switch t.key.name {
	case "lines":
		return t.insertLine(cols, named, rowid)
	case "files":
		return t.insertFile(cols, named, rowid)
	default:
		return t.refuse(admit.InsertUnsupportedRefusal(t.key.name, admit.CodeRowPlace{}))
	}
}

func (t *table) insertLine(cols []vtab.Value, named []string, rowid *int64) error {
	if cols[linesColVersion] != nil {
		return t.refuse(admit.DerivedColumnRefusal("lines", "file_version", admit.CodeRowPlace{}))
	}
	path, ok := cols[linesColPath].(string)
	if !ok || path == "" || strings.IndexByte(path, 0) >= 0 {
		return t.refuse(admit.InvalidCodeValueRefusal("lines", "path", "lines.path must be a non-empty text path."))
	}
	lineNo, ok := asInt64(cols[linesColLine])
	if !ok || lineNo < 1 {
		return t.refuse(admit.InvalidCodeValueRefusal("lines", "line", "lines.line must be a 1-based integer >= 1."))
	}
	text, ok := cols[linesColText].(string)
	if !ok || strings.IndexByte(text, 0) >= 0 {
		return t.refuse(admit.InvalidCodeValueRefusal("lines", "text", "lines.text must be non-null text without NUL bytes."))
	}
	t.m.staging.nextRowID++
	rid := t.m.staging.nextRowID
	if rowid != nil {
		*rowid = rid
	}
	if len(named) == 0 {
		named = []string{"path", "line", "text"}
	}
	t.m.staging.edits = append(t.m.staging.edits, stagedCodeEdit{
		rowID: rid,
		edit: CodeEdit{
			Alias:   t.key.alias,
			Table:   "lines",
			Op:      CodeEditInsert,
			Columns: named,
			Path:    path,
			Line:    lineNo,
			NewText: text,
		},
	})
	return nil
}

func (t *table) insertFile(cols []vtab.Value, named []string, rowid *int64) error {
	if cols[1] != nil {
		return t.refuse(admit.DerivedColumnRefusal("files", "lang", admit.CodeRowPlace{}))
	}
	if cols[2] != nil {
		return t.refuse(admit.DerivedColumnRefusal("files", "digest", admit.CodeRowPlace{}))
	}
	path, ok := cols[0].(string)
	if !ok || path == "" || strings.IndexByte(path, 0) >= 0 {
		return t.refuse(admit.InvalidCodeValueRefusal("files", "path", "files.path must be a non-empty text path."))
	}
	content, ok := cols[3].(string)
	if !ok || strings.IndexByte(content, 0) >= 0 {
		return t.refuse(admit.InvalidCodeValueRefusal("files", "content", "files.content must be non-null text without NUL bytes."))
	}
	t.m.staging.nextRowID++
	rid := t.m.staging.nextRowID
	if rowid != nil {
		*rowid = rid
	}
	if len(named) == 0 {
		named = []string{"path", "content"}
	}
	t.m.staging.edits = append(t.m.staging.edits, stagedCodeEdit{
		rowID: rid,
		edit: CodeEdit{
			Alias:   t.key.alias,
			Table:   "files",
			Op:      CodeEditInsert,
			Columns: named,
			Path:    path,
			NewText: content,
		},
	})
	return nil
}

// Update implements vtab.Updater for writable code tables (lines, definitions, files).
func (t *table) Update(oldRowid int64, cols []vtab.Value, newRowid *int64) error {
	spec, named, err := t.beginRow()
	if err != nil {
		return err
	}
	if !spec.Update {
		return t.refuse(admit.DerivedTableRefusal(t.key.alias, t.key.name, admit.CodeRowPlace{}))
	}
	if len(cols) < len(t.obj.Columns) {
		return t.refuse(admit.InvalidCodeValueRefusal(t.key.name, "", "invalid column count"))
	}
	before, idx, ok := t.currentRowValues(oldRowid)
	if !ok {
		return t.refuse(admit.InvalidCodeValueRefusal(t.key.name, "", fmt.Sprintf("row %d not found", oldRowid)))
	}
	switch t.key.name {
	case "lines":
		return t.updateLine(oldRowid, before, idx, cols, named, newRowid)
	case "definitions":
		return t.updateDefinition(oldRowid, before, idx, cols, named, newRowid)
	case "files":
		return t.updateFile(oldRowid, before, idx, cols, named, newRowid)
	default:
		return t.refuse(admit.DerivedTableRefusal(t.key.alias, t.key.name, admit.CodeRowPlace{}))
	}
}

func (t *table) updateLine(oldRowid int64, before []any, idx int, cols []vtab.Value, named []string, newRowid *int64) error {
	path, _ := before[linesColPath].(string)
	lineNo, _ := asInt64(before[linesColLine])
	oldText, _ := before[linesColText].(string)
	version, _ := before[linesColVersion].(string)
	place := admit.CodeRowPlace{Path: path, Line: lineNo}

	for _, colIdx := range []int{linesColPath, linesColLine, linesColVersion} {
		if !sameCodeScalar(before[colIdx], cols[colIdx]) {
			return t.refuse(admit.DerivedColumnRefusal("lines", t.obj.Columns[colIdx].Name, place))
		}
	}
	newText, ok := cols[linesColText].(string)
	if !ok || strings.IndexByte(newText, 0) >= 0 {
		return t.refuse(admit.InvalidCodeValueRefusal("lines", "text", "lines.text must be non-null text without NUL bytes."))
	}
	if newRowid != nil {
		*newRowid = oldRowid
	}
	if idx < len(t.m.staging.edits) {
		t.m.staging.edits[idx].edit.NewText = newText
		return nil
	}
	if version == "" {
		return t.refuse(admit.StaleVersionRefusal("lines", path))
	}
	if len(named) == 0 {
		named = []string{"text"}
	}
	t.m.staging.edits = append(t.m.staging.edits, stagedCodeEdit{
		rowID: oldRowid,
		edit: CodeEdit{
			Alias:       t.key.alias,
			Table:       "lines",
			Op:          CodeEditUpdate,
			Columns:     named,
			Path:        path,
			Line:        lineNo,
			FileVersion: version,
			OldText:     oldText,
			NewText:     newText,
		},
	})
	return nil
}

func (t *table) updateDefinition(oldRowid int64, before []any, idx int, cols []vtab.Value, named []string, newRowid *int64) error {
	id, _ := before[0].(string)
	oldName, _ := before[1].(string)
	path, _ := before[4].(string)
	lineNo, _ := asInt64(before[5])
	oldBody, _ := before[8].(string)
	version, _ := before[9].(string)
	place := admit.CodeRowPlace{Path: path, Line: lineNo, ID: id}

	// Derived columns: id(0), qualified_name(2), kind(3), path(4), line(5), col(6), lang(7), file_version(9).
	for _, colIdx := range []int{0, 2, 3, 4, 5, 6, 7, 9} {
		if !sameCodeScalar(before[colIdx], cols[colIdx]) {
			return t.refuse(admit.DerivedColumnRefusal("definitions", t.obj.Columns[colIdx].Name, place))
		}
	}
	if version == "" {
		return t.refuse(admit.StaleVersionRefusal("definitions", path))
	}

	updatingName := slices.Contains(named, "name") || (len(named) == 0 && !sameCodeScalar(before[1], cols[1]))
	updatingBody := slices.Contains(named, "body") || (len(named) == 0 && !sameCodeScalar(before[8], cols[8]))
	if updatingName && updatingBody {
		return t.refuse(admit.CombinedColumnRefusal("definitions", []string{"name", "body"}))
	}
	if !updatingName && !updatingBody {
		return t.refuse(admit.InvalidCodeValueRefusal("definitions", "", "update definitions must set either body or name."))
	}

	var startByte, endByte int64
	var hasSpan bool
	if s := t.m.scans[t.key]; s != nil && s.defSpans != nil {
		if sp, ok := s.defSpans[id]; ok {
			startByte, endByte, hasSpan = int64(sp.StartByte), int64(sp.EndByte), true
		}
	}

	if updatingName {
		newName, ok := cols[1].(string)
		if !ok || newName == "" || strings.IndexByte(newName, 0) >= 0 {
			return t.refuse(admit.InvalidCodeValueRefusal("definitions", "name", "definitions.name must be a non-empty identifier."))
		}
		if t.m.staging.stmtRenames == nil {
			t.m.staging.stmtRenames = map[string]int{}
		}
		t.m.staging.stmtRenames[newName]++
		if t.m.staging.stmtRenames[newName] > 1 {
			return t.refuse(admit.BroadRenameRefusal(fmt.Sprintf("renaming multiple definitions to the same name %q in one statement is refused; narrow the WHERE clause to one definition.", newName)))
		}
		if newRowid != nil {
			*newRowid = oldRowid
		}
		if idx < len(t.m.staging.edits) && slices.Contains(t.m.staging.edits[idx].edit.Columns, "name") {
			t.m.staging.edits[idx].edit.NewName = newName
			return nil
		}
		t.m.staging.edits = append(t.m.staging.edits, stagedCodeEdit{
			rowID: oldRowid,
			edit: CodeEdit{
				Alias:       t.key.alias,
				Table:       "definitions",
				Op:          CodeEditUpdate,
				Columns:     []string{"name"},
				Path:        path,
				Line:        lineNo,
				ID:          id,
				FileVersion: version,
				OldName:     oldName,
				NewName:     newName,
				StartByte:   startByte,
				EndByte:     endByte,
				HasSpan:     hasSpan,
			},
		})
		return nil
	}

	newBody, ok := cols[8].(string)
	if !ok || strings.IndexByte(newBody, 0) >= 0 {
		return t.refuse(admit.InvalidCodeValueRefusal("definitions", "body", "definitions.body must be non-null text without NUL bytes."))
	}
	if newRowid != nil {
		*newRowid = oldRowid
	}
	if idx < len(t.m.staging.edits) && slices.Contains(t.m.staging.edits[idx].edit.Columns, "body") {
		t.m.staging.edits[idx].edit.NewText = newBody
		return nil
	}
	t.m.staging.edits = append(t.m.staging.edits, stagedCodeEdit{
		rowID: oldRowid,
		edit: CodeEdit{
			Alias:       t.key.alias,
			Table:       "definitions",
			Op:          CodeEditUpdate,
			Columns:     []string{"body"},
			Path:        path,
			Line:        lineNo,
			ID:          id,
			FileVersion: version,
			OldText:     oldBody,
			NewText:     newBody,
			StartByte:   startByte,
			EndByte:     endByte,
			HasSpan:     hasSpan,
		},
	})
	return nil
}

func (t *table) updateFile(oldRowid int64, before []any, idx int, cols []vtab.Value, named []string, newRowid *int64) error {
	path, _ := before[0].(string)
	digest, _ := before[2].(string)
	oldContent, _ := before[3].(string)
	place := admit.CodeRowPlace{Path: path}

	for _, colIdx := range []int{0, 1, 2} {
		if !sameCodeScalar(before[colIdx], cols[colIdx]) {
			return t.refuse(admit.DerivedColumnRefusal("files", t.obj.Columns[colIdx].Name, place))
		}
	}
	newContent, ok := cols[3].(string)
	if !ok || strings.IndexByte(newContent, 0) >= 0 {
		return t.refuse(admit.InvalidCodeValueRefusal("files", "content", "files.content must be non-null text without NUL bytes."))
	}
	if newRowid != nil {
		*newRowid = oldRowid
	}
	if idx < len(t.m.staging.edits) {
		t.m.staging.edits[idx].edit.NewText = newContent
		return nil
	}
	if digest == "" {
		return t.refuse(admit.StaleVersionRefusal("files", path))
	}
	if len(named) == 0 {
		named = []string{"content"}
	}
	t.m.staging.edits = append(t.m.staging.edits, stagedCodeEdit{
		rowID: oldRowid,
		edit: CodeEdit{
			Alias:       t.key.alias,
			Table:       "files",
			Op:          CodeEditUpdate,
			Columns:     named,
			Path:        path,
			FileVersion: digest,
			OldText:     oldContent,
			NewText:     newContent,
		},
	})
	return nil
}

// Delete implements vtab.Updater for writable code tables (lines, definitions, files).
func (t *table) Delete(oldRowid int64) error {
	spec, _, err := t.beginRow()
	if err != nil {
		return err
	}
	if !spec.Delete {
		return t.refuse(admit.DerivedTableRefusal(t.key.alias, t.key.name, admit.CodeRowPlace{}))
	}
	before, idx, ok := t.currentRowValues(oldRowid)
	if !ok {
		return t.refuse(admit.InvalidCodeValueRefusal(t.key.name, "", fmt.Sprintf("row %d not found", oldRowid)))
	}
	// Deleting a row that was inserted in this same transaction cancels the insert.
	if idx < len(t.m.staging.edits) {
		if t.m.staging.edits[idx].edit.Op == CodeEditInsert {
			t.m.staging.edits = slices.Delete(t.m.staging.edits, idx, idx+1)
			return nil
		}
		// Replacing a staged UPDATE with DELETE preserves the original base row values.
		key := codeRowKey{alias: strings.ToLower(t.key.alias), table: t.key.name, rowID: oldRowid}
		if base, exists := t.m.staging.baseRows[key]; exists {
			before = cloneAnySlice(base)
		}
		t.m.staging.edits = slices.Delete(t.m.staging.edits, idx, idx+1)
	}
	var edit CodeEdit
	switch t.key.name {
	case "lines":
		path, _ := before[linesColPath].(string)
		lineNo, _ := asInt64(before[linesColLine])
		oldText, _ := before[linesColText].(string)
		version, _ := before[linesColVersion].(string)
		if version == "" {
			return t.refuse(admit.StaleVersionRefusal("lines", path))
		}
		edit = CodeEdit{
			Alias:       t.key.alias,
			Table:       "lines",
			Op:          CodeEditDelete,
			Path:        path,
			Line:        lineNo,
			FileVersion: version,
			OldText:     oldText,
		}
	case "definitions":
		id, _ := before[0].(string)
		path, _ := before[4].(string)
		lineNo, _ := asInt64(before[5])
		oldBody, _ := before[8].(string)
		version, _ := before[9].(string)
		if version == "" {
			return t.refuse(admit.StaleVersionRefusal("definitions", path))
		}
		var startByte, endByte int64
		var hasSpan bool
		if s := t.m.scans[t.key]; s != nil && s.defSpans != nil {
			if sp, ok := s.defSpans[id]; ok {
				startByte, endByte, hasSpan = int64(sp.StartByte), int64(sp.EndByte), true
			}
		}
		edit = CodeEdit{
			Alias:       t.key.alias,
			Table:       "definitions",
			Op:          CodeEditDelete,
			Path:        path,
			Line:        lineNo,
			ID:          id,
			FileVersion: version,
			OldText:     oldBody,
			StartByte:   startByte,
			EndByte:     endByte,
			HasSpan:     hasSpan,
		}
	case "files":
		path, _ := before[0].(string)
		digest, _ := before[2].(string)
		oldContent, _ := before[3].(string)
		if digest == "" {
			return t.refuse(admit.StaleVersionRefusal("files", path))
		}
		edit = CodeEdit{
			Alias:       t.key.alias,
			Table:       "files",
			Op:          CodeEditDelete,
			Path:        path,
			FileVersion: digest,
			OldText:     oldContent,
		}
	default:
		return t.refuse(admit.DerivedTableRefusal(t.key.alias, t.key.name, admit.CodeRowPlace{}))
	}
	t.m.staging.edits = append(t.m.staging.edits, stagedCodeEdit{rowID: oldRowid, edit: edit})
	return nil
}

// currentRowValues returns the row's current column values and the index of
// its latest staged edit (or len(edits) when unmodified).
func (t *table) currentRowValues(rowID int64) ([]any, int, bool) {
	if t.m == nil || t.m.staging == nil {
		return nil, 0, false
	}
	alias := strings.ToLower(t.key.alias)
	key := codeRowKey{alias: alias, table: t.key.name, rowID: rowID}
	for i := len(t.m.staging.edits) - 1; i >= 0; i-- {
		st := t.m.staging.edits[i]
		if strings.ToLower(st.edit.Alias) == alias && st.edit.Table == t.key.name && st.rowID == rowID {
			if st.edit.Op == CodeEditDelete {
				return nil, 0, false
			}
			if st.edit.Op == CodeEditInsert {
				return t.stagedInsertSlice(st.edit), i, true
			}
			if base, exists := t.m.staging.baseRows[key]; exists {
				if overlaid, alive := t.m.staging.overlayBaseRow(alias, t.key.name, rowID, base); alive {
					return overlaid, i, true
				}
			}
			return nil, 0, false
		}
	}
	base, ok := t.m.staging.baseRows[key]
	if !ok {
		return nil, 0, false
	}
	return cloneAnySlice(base), len(t.m.staging.edits), true
}

func (t *table) stagedInsertSlice(e CodeEdit) []any {
	switch e.Table {
	case "lines":
		return []any{e.Path, e.Line, e.NewText, e.FileVersion}
	case "files":
		return []any{e.Path, "", "", e.NewText}
	default:
		return nil
	}
}

// overlayBaseRow applies any staged edit for rowID onto a base row copy.
// Returns (row, false) if the row was staged for deletion.
func (s *codeStagingState) overlayBaseRow(alias, tableName string, rowID int64, base []any) ([]any, bool) {
	alias = strings.ToLower(alias)
	out := cloneAnySlice(base)
	for _, st := range s.edits {
		if strings.ToLower(st.edit.Alias) != alias || st.edit.Table != tableName || st.rowID != rowID {
			continue
		}
		switch st.edit.Op {
		case CodeEditDelete:
			return nil, false
		case CodeEditUpdate:
			switch tableName {
			case "lines":
				out[linesColText] = st.edit.NewText
			case "files":
				out[3] = st.edit.NewText
			case "definitions":
				if slices.Contains(st.edit.Columns, "name") {
					out[1] = st.edit.NewName
				}
				if slices.Contains(st.edit.Columns, "body") {
					out[8] = st.edit.NewText
				}
			}
		}
	}
	return out, true
}

func (s *codeStagingState) stagedInsertsFor(alias, tableName string) []stagedCodeEdit {
	alias = strings.ToLower(alias)
	var out []stagedCodeEdit
	for _, st := range s.edits {
		if strings.ToLower(st.edit.Alias) == alias && st.edit.Table == tableName && st.edit.Op == CodeEditInsert {
			out = append(out, st)
		}
	}
	return out
}

func stableCodeKey(tableName string, row []any) string {
	switch tableName {
	case "definitions", "files":
		if len(row) > 0 {
			if s, ok := row[0].(string); ok {
				return s
			}
		}
	case "lines":
		if len(row) >= 2 {
			p, _ := row[0].(string)
			n, _ := asInt64(row[1])
			return p + "\x00" + strconv.FormatInt(n, 10)
		}
	}
	return fmt.Sprint(row)
}

func sameCodeScalar(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if ai, ok := asInt64(a); ok {
		bi, bok := asInt64(b)
		return bok && ai == bi
	}
	return a == b
}

func cloneScalar(v any) any {
	if b, ok := v.([]byte); ok {
		return slices.Clone(b)
	}
	return v
}

func cloneAnySlice(in []any) []any {
	if in == nil {
		return nil
	}
	out := make([]any, len(in))
	for i, v := range in {
		out[i] = cloneScalar(v)
	}
	return out
}

func cloneStagedCodeEdits(in []stagedCodeEdit) []stagedCodeEdit {
	if len(in) == 0 {
		return nil
	}
	out := make([]stagedCodeEdit, len(in))
	for i, st := range in {
		out[i] = stagedCodeEdit{rowID: st.rowID, edit: st.edit.Clone()}
	}
	return out
}

func cloneCodeBaseRows(in map[codeRowKey][]any) map[codeRowKey][]any {
	out := make(map[codeRowKey][]any, len(in))
	for k, v := range in {
		out[k] = cloneAnySlice(v)
	}
	return out
}

var _ vtab.Updater = (*table)(nil)
