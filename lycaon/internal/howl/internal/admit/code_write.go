package admit

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/schema"
)

// CodeWriteForm identifies the SQL DML form used against a writable code table.
type CodeWriteForm string

const (
	CodeWriteFormInsert       CodeWriteForm = "insert"
	CodeWriteFormInsertSelect CodeWriteForm = "insert_select"
	CodeWriteFormUpdate       CodeWriteForm = "update"
	CodeWriteFormDelete       CodeWriteForm = "delete"
)

// Structured reasons for CodeWriteRefusal.
const (
	CodeRefusalDerivedTable      = "derived_table"
	CodeRefusalDerivedColumn     = "derived_column"
	CodeRefusalInsertUnsupported = "insert_unsupported"
	CodeRefusalConflictClause    = "conflict_clause"
	CodeRefusalCombinedColumns   = "combined_rename_and_body"
	CodeRefusalBroadRename       = "broad_rename"
	CodeRefusalMixedTransaction  = "mixed_transaction"
	CodeRefusalInvalidValue      = "invalid_value"
	CodeRefusalStaleVersion      = "stale_version"
)

// CodeWriteSpec declares the allowed write forms and writable columns for one
// code table in the folder database.
type CodeWriteSpec struct {
	Table                 string
	Insert                bool
	Update                bool
	Delete                bool
	InsertColumns         []string
	UpdateColumns         []string
	ExclusiveUpdateGroups [][]string
}

// DefaultTarget returns the primary writable table or column for this spec.
func (s CodeWriteSpec) DefaultTarget() string {
	if len(s.UpdateColumns) > 0 {
		return s.Table + "." + s.UpdateColumns[0]
	}
	return s.Table
}

// DefaultWritableCode returns the canonical write specifications for the three
// writable code tables in a folder database: lines, definitions, and files.
func DefaultWritableCode() map[string]CodeWriteSpec {
	return map[string]CodeWriteSpec{
		"lines": {
			Table:         "lines",
			Insert:        true,
			Update:        true,
			Delete:        true,
			InsertColumns: []string{"path", "line", "text"},
			UpdateColumns: []string{"text"},
		},
		"definitions": {
			Table:                 "definitions",
			Insert:                false,
			Update:                true,
			Delete:                true,
			UpdateColumns:         []string{"body", "name"},
			ExclusiveUpdateGroups: [][]string{{"name", "body"}},
		},
		"files": {
			Table:         "files",
			Insert:        true,
			Update:        true,
			Delete:        true,
			InsertColumns: []string{"path", "content"},
			UpdateColumns: []string{"content"},
		},
	}
}

// CodeRowPlace locates a specific source row when known at refusal time.
type CodeRowPlace struct {
	Path string
	Line int64
	ID   string
}

func (p CodeRowPlace) pathLine() string {
	switch {
	case p.Path != "" && p.Line > 0:
		return p.Path + ":" + strconv.FormatInt(p.Line, 10)
	case p.Path != "":
		return p.Path
	default:
		return "<path>:<line>"
	}
}

func (p CodeRowPlace) pathOrPlaceholder() string {
	if p.Path != "" {
		return p.Path
	}
	return "<path>"
}

func (p CodeRowPlace) idOrPlaceholder(placeholder string) string {
	if p.ID != "" {
		return p.ID
	}
	return placeholder
}

// CodeWriteRefusal explains why a write to a code or derived-fact relation was
// refused, naming the writable text/table to change instead and the row place
// when known.
type CodeWriteRefusal struct {
	Table   string
	Column  string
	Reason  string
	Target  string
	Path    string
	Line    int64
	ID      string
	Message string
}

func (e *CodeWriteRefusal) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// DerivedTableRefusal builds the actionable refusal for writing to a derived
// graph table, view, or host catalog table.
func DerivedTableRefusal(db, table string, place CodeRowPlace) *CodeWriteRefusal {
	db, table = Fold(db), Fold(table)
	ref := &CodeWriteRefusal{
		Table:  table,
		Reason: CodeRefusalDerivedTable,
		Path:   place.Path,
		Line:   place.Line,
		ID:     place.ID,
	}
	if db == schema.CatalogSchema {
		ref.Message = fmt.Sprintf("catalog.%s is host-owned metadata.", table)
		return ref
	}
	pl := place.pathLine()
	switch table {
	case "nodes":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("nodes is derived from the syntax tree; edit lines at %s (or definitions.body if this node is a definition).", pl)
	case "refs":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("refs is derived; edit lines at %s, or rename definitions.name where id='%s'.", pl, place.idOrPlaceholder("<target_id>"))
	case "calls":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("calls is derived; edit lines at %s or definitions.body where id='%s'.", pl, place.idOrPlaceholder("<caller_id>"))
	case "unresolved_calls", "call_candidates":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("%s is derived; edit lines at %s.", table, pl)
	case "imports":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("imports is derived; edit lines at %s.", pl)
	case "packages", "exports":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("%s is derived from manifests and source; edit lines at %s.", table, pl)
	case "parameters", "arguments", "returns":
		ref.Target = "definitions.body"
		ref.Message = fmt.Sprintf("%s is derived; edit definitions.body where id='%s' (or lines at the call/definition site).", table, place.idOrPlaceholder("<function_id>"))
	case "edges", "dependencies":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("%s is derived data/control flow; edit definitions.body or lines at the source/target site.", table)
	case "snapshot", "capabilities", "coverage", "diagnostics":
		ref.Message = fmt.Sprintf("%s is host-derived metadata and cannot be written.", table)
	case "comparison", "changes", "base_calls", "definition_pairs", "changed_values":
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("%s is a derived comparison view; edit lines at %s or definitions.body where id='%s'.", table, pl, place.idOrPlaceholder("<after_id>"))
	default:
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("%s is derived from source and cannot be written; edit lines at %s or definitions.body.", table, pl)
	}
	return ref
}

// DerivedColumnRefusal builds the actionable refusal for writing to a derived
// or host-owned column of a writable code table.
func DerivedColumnRefusal(table, col string, place CodeRowPlace) *CodeWriteRefusal {
	table, col = Fold(table), Fold(col)
	ref := &CodeWriteRefusal{
		Table:  table,
		Column: col,
		Reason: CodeRefusalDerivedColumn,
		Path:   place.Path,
		Line:   place.Line,
		ID:     place.ID,
	}
	switch table {
	case "lines":
		ref.Target = "lines.text"
		ref.Message = fmt.Sprintf("lines.%s is host-owned; update lines.text, or insert/delete rows at the target path and line.", col)
	case "definitions":
		ref.Target = "definitions.body"
		ref.Message = fmt.Sprintf("definitions.%s is derived from source; edit definitions.body (id=%s) or lines at %s.", col, place.idOrPlaceholder("<id>"), place.pathLine())
	case "files":
		ref.Target = "files.content"
		ref.Message = fmt.Sprintf("files.%s is derived; update files.content or lines for %s.", col, place.pathOrPlaceholder())
	default:
		ref.Target = "lines"
		ref.Message = fmt.Sprintf("%s.%s is derived from source; edit lines at %s.", table, col, place.pathLine())
	}
	return ref
}

// InsertUnsupportedRefusal builds the refusal for INSERT into a code table
// without an unambiguous insertion point (such as definitions).
func InsertUnsupportedRefusal(table string, place CodeRowPlace) *CodeWriteRefusal {
	table = Fold(table)
	return &CodeWriteRefusal{
		Table:   table,
		Reason:  CodeRefusalInsertUnsupported,
		Target:  "lines",
		Path:    place.Path,
		Line:    place.Line,
		ID:      place.ID,
		Message: fmt.Sprintf("%s has no insertion point; insert into lines at %s.", table, place.pathLine()),
	}
}

// CombinedColumnRefusal builds the refusal for updating mutually exclusive
// columns (such as definitions.name and definitions.body) in one statement.
func CombinedColumnRefusal(table string, cols []string) *CodeWriteRefusal {
	table = Fold(table)
	return &CodeWriteRefusal{
		Table:   table,
		Reason:  CodeRefusalCombinedColumns,
		Target:  "definitions.body",
		Message: fmt.Sprintf("cannot combine %s columns (%s) in one statement; update one column at a time.", table, strings.Join(cols, ", ")),
	}
}

// BroadRenameRefusal builds the refusal for an unconstrained or colliding
// definitions.name rename statement.
func BroadRenameRefusal(detail string) *CodeWriteRefusal {
	return &CodeWriteRefusal{
		Table:   "definitions",
		Column:  "name",
		Reason:  CodeRefusalBroadRename,
		Target:  "definitions.name",
		Message: detail,
	}
}

// MixedTransactionRefusal builds the refusal for mixing code-table edits with
// persistent saved-table writes in the same SQL transaction.
func MixedTransactionRefusal() *CodeWriteRefusal {
	return &CodeWriteRefusal{
		Reason:  CodeRefusalMixedTransaction,
		Message: "cannot mix code-table edits with persistent saved-table writes in the same transaction; commit or roll back first.",
	}
}

// InvalidCodeValueRefusal builds the refusal for an invalid row value staged
// against a writable code table.
func InvalidCodeValueRefusal(table, col, detail string) *CodeWriteRefusal {
	return &CodeWriteRefusal{
		Table:   Fold(table),
		Column:  Fold(col),
		Reason:  CodeRefusalInvalidValue,
		Message: detail,
	}
}

// StaleVersionRefusal builds the refusal for a row missing a pinned
// file_version or digest.
func StaleVersionRefusal(table, path string) *CodeWriteRefusal {
	return &CodeWriteRefusal{
		Table:   Fold(table),
		Column:  "file_version",
		Reason:  CodeRefusalStaleVersion,
		Path:    path,
		Message: fmt.Sprintf("%s row for %s has no pinned file_version; re-read the table before editing.", Fold(table), CodeRowPlace{Path: path}.pathOrPlaceholder()),
	}
}

// HasCodeWrites reports whether the compiled plan stages one or more
// code-table edits against writable code relations.
func (p *Plan) HasCodeWrites() bool {
	return p != nil && p.Explain == 0 && len(p.CodeWrites) > 0
}

func (a Policy) isCodeSchema(db string) bool {
	db = Fold(db)
	return (db == "" || db == "main") && !a.Records
}

func (a Policy) isCodeObject(db, name string) bool {
	obj := a.Object(db, name)
	return obj.Kind == schema.Graph || obj.Kind == schema.View
}

func (a Policy) writableCode(db, name string) (CodeWriteSpec, bool) {
	if a.ReadOnly || !a.isCodeSchema(db) {
		return CodeWriteSpec{}, false
	}
	name = Fold(name)
	if a.IsSavedOverride(db, name) {
		return CodeWriteSpec{}, false
	}
	spec, ok := a.WritableCode[name]
	return spec, ok
}

// checkCodeWriteRefusal refuses disallowed writes, derived-fact writes, and
// schema changes targeting code tables or graph relations. When Policy.ReadOnly
// is true, it returns nil so the standard read-only refusal applies.
func (a Policy) checkCodeWriteRefusal(p *Plan, v Action) *Refusal {
	if len(a.WritableCode) == 0 || a.metadata || a.ReadOnly {
		return nil
	}
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	if ref := a.checkCodeProtectedDDL(v, db, x, y); ref != nil {
		return ref
	}
	switch v.Code {
	case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
		if db == schema.CatalogSchema {
			return &Refusal{Code: v.Code, CodeWrite: DerivedTableRefusal(db, x, CodeRowPlace{})}
		}
		if !a.isCodeSchema(db) {
			return nil
		}
		if !a.isCodeObject(db, x) {
			return nil
		}
		// A trigger never writes a code or graph relation.
		if v.Origin != "" {
			return schemaProtected(v.Code, x, v.Origin)
		}
		spec, ok := a.writableCode(db, x)
		if !ok {
			return &Refusal{Code: v.Code, CodeWrite: DerivedTableRefusal(db, x, CodeRowPlace{})}
		}
		return a.checkCodeDML(p, v, spec, db, x)
	default:
		return nil
	}
}

func (a Policy) checkCodeProtectedDDL(v Action, db, x, y string) *Refusal {
	var schemaName, target string
	switch v.Code {
	case sqlite.AuthDropTable, sqlite.AuthDropVTable, sqlite.AuthDropView, sqlite.AuthDropTrigger:
		schemaName, target = db, x
	case sqlite.AuthCreateTrigger, sqlite.AuthCreateTempTrigger, sqlite.AuthCreateIndex, sqlite.AuthDropIndex:
		schemaName, target = db, y
	case sqlite.AuthAlterTable:
		schemaName, target = x, y
	default:
		return nil
	}
	if a.isCodeObject(schemaName, target) {
		return schemaProtected(v.Code, target, "")
	}
	return nil
}

func (a Policy) checkCodeDML(p *Plan, v Action, spec CodeWriteSpec, db, table string) *Refusal {
	if hasConflictClause(p.Tokens) {
		return &Refusal{
			Code: v.Code,
			CodeWrite: &CodeWriteRefusal{
				Table:   table,
				Reason:  CodeRefusalConflictClause,
				Target:  spec.DefaultTarget(),
				Message: fmt.Sprintf("conflict clauses (REPLACE, OR, ON CONFLICT) are not supported on code table %s.", table),
			},
		}
	}
	switch v.Code {
	case sqlite.AuthDelete:
		if !spec.Delete {
			return &Refusal{Code: v.Code, CodeWrite: DerivedTableRefusal(db, table, CodeRowPlace{})}
		}
		p.CodeForm = CodeWriteFormDelete
		return nil
	case sqlite.AuthUpdate:
		if !spec.Update {
			return &Refusal{Code: v.Code, CodeWrite: DerivedTableRefusal(db, table, CodeRowPlace{})}
		}
		// SQLite reports one column per AuthUpdate callback; validate all
		// updated columns together in checkCodeUpdates after prepare finishes.
		p.CodeForm = CodeWriteFormUpdate
		return nil
	case sqlite.AuthInsert:
		if !spec.Insert {
			return &Refusal{Code: v.Code, CodeWrite: InsertUnsupportedRefusal(table, CodeRowPlace{})}
		}
		p.CodeForm = CodeWriteFormInsert
		if insertUsesSelect(p.Tokens) {
			p.CodeForm = CodeWriteFormInsertSelect
		}
		cols := a.insertColumns(p.Tokens, db, table)
		if len(cols) == 0 {
			return &Refusal{
				Code: v.Code,
				CodeWrite: InvalidCodeValueRefusal(
					table, "",
					fmt.Sprintf("insert into %s requires explicit columns (%s).", table, strings.Join(spec.InsertColumns, ", ")),
				),
			}
		}
		for _, col := range cols {
			if !slices.Contains(spec.InsertColumns, col) {
				return &Refusal{Code: v.Code, CodeWrite: DerivedColumnRefusal(table, col, CodeRowPlace{})}
			}
		}
		return nil
	default:
		return nil
	}
}

func (a Policy) recordCodeWrite(p *Plan, v Action) bool {
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	if _, ok := a.writableCode(db, x); !ok {
		return false
	}
	o := Object{db, x}
	if p.CodeWrites == nil {
		p.CodeWrites = map[Object]bool{}
	}
	p.CodeWrites[o] = true
	if p.CodeWriteCols == nil {
		p.CodeWriteCols = map[Object]map[string]bool{}
	}
	if p.CodeWriteCols[o] == nil {
		p.CodeWriteCols[o] = map[string]bool{}
	}
	switch v.Code {
	case sqlite.AuthUpdate:
		if y != "" {
			p.CodeWriteCols[o][y] = true
		}
	case sqlite.AuthInsert:
		for _, c := range a.insertColumns(p.Tokens, db, x) {
			p.CodeWriteCols[o][c] = true
		}
	default:
	}
	return true
}

func (a Policy) checkCodeUpdates(p *Plan) *Refusal {
	if p.CodeForm != CodeWriteFormUpdate || len(p.CodeWriteCols) == 0 {
		return nil
	}
	for obj, colSet := range p.CodeWriteCols {
		spec, ok := a.WritableCode[obj.Name]
		if !ok {
			continue
		}
		cols := slices.Sorted(maps.Keys(colSet))
		for _, col := range cols {
			if !slices.Contains(spec.UpdateColumns, col) {
				return &Refusal{Code: sqlite.AuthUpdate, CodeWrite: DerivedColumnRefusal(obj.Name, col, CodeRowPlace{})}
			}
		}
		for _, group := range spec.ExclusiveUpdateGroups {
			matched := 0
			for _, g := range group {
				if colSet[g] {
					matched++
				}
			}
			if matched > 1 {
				return &Refusal{Code: sqlite.AuthUpdate, CodeWrite: CombinedColumnRefusal(obj.Name, group)}
			}
		}
		if obj.Name == "definitions" && colSet["name"] && !hasTopLevelWhere(p.Tokens) {
			return &Refusal{
				Code:      sqlite.AuthUpdate,
				CodeWrite: BroadRenameRefusal("renaming definitions.name requires a WHERE clause targeting specific definition(s)."),
			}
		}
	}
	return nil
}

// checkCodeTargetDDL refuses ALTER TABLE / DROP TABLE / DROP VIEW on a graph
// relation or view before SQLite rejects virtual-table ALTER with a generic
// SQL error.
func (a Policy) checkCodeTargetDDL(tokens []string) *Refusal {
	if len(a.WritableCode) == 0 || a.ReadOnly {
		return nil
	}
	code, target, ok := a.codeTarget(tokens)
	if !ok {
		return nil
	}
	return schemaProtected(code, target, "")
}

func (a Policy) codeTarget(tokens []string) (sqlite.AuthorizerActionCode, string, bool) {
	if len(tokens) < 3 {
		return 0, "", false
	}
	kind := Fold(tokens[1])
	if kind != "table" && kind != "view" {
		return 0, "", false
	}
	var code sqlite.AuthorizerActionCode
	rest := tokens[2:]
	switch Fold(tokens[0]) {
	case "alter":
		if kind != "table" {
			return 0, "", false
		}
		code = sqlite.AuthAlterTable
	case "drop":
		if kind == "view" {
			code = sqlite.AuthDropView
		} else {
			code = sqlite.AuthDropTable
		}
		if len(rest) > 2 && Fold(rest[0]) == "if" && Fold(rest[1]) == "exists" {
			rest = rest[2:]
		}
	default:
		return 0, "", false
	}
	var db string
	if len(rest) > 2 && rest[1] == "." {
		db, rest = Identifier(rest[0]), rest[2:]
	}
	if len(rest) == 0 {
		return 0, "", false
	}
	name := Identifier(rest[0])
	if !a.isCodeObject(db, name) {
		return 0, "", false
	}
	return code, name, true
}

// hasTopLevelWhere reports whether tokens contain a top-level WHERE keyword.
func hasTopLevelWhere(tokens []string) bool {
	depth := 0
	for _, tok := range tokens {
		switch tok {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 && Fold(tok) == "where" {
				return true
			}
		}
	}
	return false
}
