package admit

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
)

// Structured refusal reasons for writable record-relation request validation.
const (
	ReasonRowsArePermanent       = "rows_are_permanent"
	ReasonCheckImmutable         = "check_immutable"
	ReasonConflictClause         = "conflict_clause"
	ReasonSchemaProtected        = "schema_protected"
	ReasonNameReserved           = "name_reserved"
	ReasonWriteContextNotAllowed = "write_context_not_allowed"
)

// HostOwnedError reports a write statement that named a host-owned column or
// rowid alias (COMMAND_DATABASE_HOST_OWNED).
type HostOwnedError struct {
	Table  string
	Column string
}

func (e *HostOwnedError) Error() string {
	return fmt.Sprintf("host-owned column %s.%s cannot be written", e.Table, e.Column)
}

// RequestInvalidError reports a typed refusal on a writable record relation
// (COMMAND_PLAN_INVALID).
type RequestInvalidError struct {
	Table   string
	Reason  string
	RowID   string
	Trigger string
}

func (e *RequestInvalidError) Error() string {
	if e.Trigger != "" {
		return fmt.Sprintf("request write to %s refused (%s, trigger %s)", e.Table, e.Reason, e.Trigger)
	}
	if e.RowID != "" {
		return fmt.Sprintf("request write to %s refused (%s, row %s)", e.Table, e.Reason, e.RowID)
	}
	if e.Table != "" {
		return fmt.Sprintf("request write to %s refused (%s)", e.Table, e.Reason)
	}
	return fmt.Sprintf("request write refused (%s)", e.Reason)
}

// HasRequestWrites reports whether the compiled plan stages one or more
// host-request mutations against writable record relations.
func (p *Plan) HasRequestWrites() bool {
	return p != nil && p.Explain == 0 && len(p.RequestWrites) > 0
}

func (a Policy) requestAdapterActive() bool {
	return len(a.WritableRecords) > 0 || len(a.ReservedRequestNames) > 0
}

func (a Policy) isRecordsSchema(db string) bool {
	db = Fold(db)
	if a.Records && db == "main" {
		return true
	}
	return a.RecordsSchemas[db]
}

func (a Policy) writableSpec(db, name string) (recordrelations.WriteSpec, bool) {
	if len(a.WritableRecords) == 0 {
		return recordrelations.WriteSpec{}, false
	}
	if db != "" && !a.isRecordsSchema(db) {
		return recordrelations.WriteSpec{}, false
	}
	spec, ok := a.WritableRecords[Fold(name)]
	return spec, ok
}

// checkRecordWriteRefusal evaluates structured refusal rules driven by
// WriteSpec metadata and reserved request names. A non-nil *Refusal immediately
// denies the authorizer callback.
func (a Policy) checkRecordWriteRefusal(p *Plan, v Action) *Refusal {
	if !a.requestAdapterActive() || a.metadata {
		return nil
	}
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)

	// 1. Reserved request-table shadowing in TEMP or any schema.
	if ref := a.checkReservedShadowing(v, x, y); ref != nil {
		return ref
	}

	// 2. DDL protection in records schemas and on writable request tables.
	if ref := a.checkProtectedDDL(v, db, x, y); ref != nil {
		return ref
	}

	// 3. DML against writable record relations (or any record relation in trigger context).
	switch v.Code {
	case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
		if spec, ok := a.writableSpec(db, x); ok {
			return a.validateRequestDML(p, v, spec, x, y)
		}
		if v.Origin != "" && a.Objects[x].Kind == schema.Record {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:   x,
					Reason:  ReasonSchemaProtected,
					Trigger: v.Origin,
				},
			}
		}
	default:
	}
	return nil
}

func (a Policy) checkReservedShadowing(v Action, x, y string) *Refusal {
	if len(a.ReservedRequestNames) == 0 {
		return nil
	}
	var created string
	switch v.Code {
	case sqlite.AuthCreateTempTable, sqlite.AuthCreateTempView, sqlite.AuthCreateTempTrigger, sqlite.AuthCreateTempIndex,
		sqlite.AuthCreateTable, sqlite.AuthCreateView, sqlite.AuthCreateTrigger, sqlite.AuthCreateIndex:
		created = x
	default:
		return nil
	}
	if created != "" && a.ReservedRequestNames[created] {
		return &Refusal{
			Code: v.Code,
			RequestInvalid: &RequestInvalidError{
				Table:  created,
				Reason: ReasonNameReserved,
			},
		}
	}
	// Also refuse CREATE TEMP TRIGGER on a reserved/host table.
	if v.Code == sqlite.AuthCreateTempTrigger && (a.ReservedRequestNames[y] || a.Objects[y].Kind == schema.Record) {
		return &Refusal{
			Code: v.Code,
			RequestInvalid: &RequestInvalidError{
				Table:  y,
				Reason: ReasonSchemaProtected,
			},
		}
	}
	return nil
}

func (a Policy) checkProtectedDDL(v Action, db, x, y string) *Refusal {
	switch v.Code {
	case sqlite.AuthCreateTable, sqlite.AuthDropTable, sqlite.AuthDropVTable,
		sqlite.AuthCreateView, sqlite.AuthDropView,
		sqlite.AuthCreateTrigger, sqlite.AuthDropTrigger:
		target := x
		if v.Code == sqlite.AuthCreateTrigger && y != "" && a.Objects[y].Kind == schema.Record {
			target = y
		}
		if a.isRecordsSchema(db) || a.Objects[target].Kind == schema.Record {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  target,
					Reason: ReasonSchemaProtected,
				},
			}
		}
	case sqlite.AuthCreateIndex, sqlite.AuthDropIndex:
		if a.isRecordsSchema(db) || a.Objects[y].Kind == schema.Record {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  y,
					Reason: ReasonSchemaProtected,
				},
			}
		}
	case sqlite.AuthAlterTable:
		if a.isRecordsSchema(x) || a.Objects[y].Kind == schema.Record {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  y,
					Reason: ReasonSchemaProtected,
				},
			}
		}
	default:
	}
	return nil
}

func (a Policy) validateRequestDML(p *Plan, v Action, spec recordrelations.WriteSpec, table, col string) *Refusal {
	// Trigger context writes are always refused, naming the trigger.
	if v.Origin != "" {
		return &Refusal{
			Code: v.Code,
			RequestInvalid: &RequestInvalidError{
				Table:   table,
				Reason:  ReasonSchemaProtected,
				Trigger: v.Origin,
			},
		}
	}
	// Conflict clauses (OR REPLACE/IGNORE/ROLLBACK/ABORT/FAIL, REPLACE, ON CONFLICT).
	if hasConflictClause(p.Tokens) {
		return &Refusal{
			Code: v.Code,
			RequestInvalid: &RequestInvalidError{
				Table:  table,
				Reason: ReasonConflictClause,
			},
		}
	}
	switch v.Code {
	case sqlite.AuthDelete:
		if !spec.AllowsForm(recordrelations.WriteFormDelete) {
			reason := ReasonWriteContextNotAllowed
			if spec.PermanentRows {
				reason = ReasonRowsArePermanent
			}
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  table,
					Reason: reason,
				},
			}
		}
		return nil

	case sqlite.AuthUpdate:
		if spec.IsHostColumn(col) {
			return &Refusal{
				Code: v.Code,
				HostOwned: &HostOwnedError{
					Table:  table,
					Column: col,
				},
			}
		}
		if spec.ImmutableRows {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  table,
					Reason: ReasonCheckImmutable,
				},
			}
		}
		if !spec.AllowsForm(recordrelations.WriteFormUpdate) {
			reason := ReasonCheckImmutable
			if spec.PermanentRows {
				reason = ReasonRowsArePermanent
			}
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  table,
					Reason: reason,
				},
			}
		}
		if !spec.AllowsUpdateColumn(col) {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  table,
					Reason: ReasonCheckImmutable,
				},
			}
		}
		return nil

	case sqlite.AuthInsert:
		isSelect := insertUsesSelect(p.Tokens)
		if isSelect && !spec.AllowsForm(recordrelations.WriteFormInsertSelect) {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  table,
					Reason: ReasonWriteContextNotAllowed,
				},
			}
		}
		if !isSelect && !spec.AllowsForm(recordrelations.WriteFormInsert) {
			return &Refusal{
				Code: v.Code,
				RequestInvalid: &RequestInvalidError{
					Table:  table,
					Reason: ReasonWriteContextNotAllowed,
				},
			}
		}
		cols, explicit := extractInsertColumns(p.Tokens, table)
		if !explicit {
			if len(spec.HostColumns) > 0 {
				return &Refusal{
					Code: v.Code,
					HostOwned: &HostOwnedError{
						Table:  table,
						Column: spec.HostColumns[0],
					},
				}
			}
			return nil
		}
		for _, c := range cols {
			if spec.IsHostColumn(c) {
				return &Refusal{
					Code: v.Code,
					HostOwned: &HostOwnedError{
						Table:  table,
						Column: c,
					},
				}
			}
		}
		return nil
	default:
	}
	return nil
}

// recordRequestWrite records a validated writable record-relation mutation on p.
func (a Policy) recordRequestWrite(p *Plan, v Action) bool {
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	if _, ok := a.writableSpec(db, x); !ok {
		return false
	}
	o := Object{db, x}
	if p.RequestWrites == nil {
		p.RequestWrites = map[Object]bool{}
	}
	p.RequestWrites[o] = true
	if p.RequestWriteCols == nil {
		p.RequestWriteCols = map[Object]map[string]bool{}
	}
	if p.RequestWriteCols[o] == nil {
		p.RequestWriteCols[o] = map[string]bool{}
	}
	switch v.Code {
	case sqlite.AuthUpdate:
		if y != "" {
			p.RequestWriteCols[o][y] = true
		}
	case sqlite.AuthInsert:
		cols, explicit := extractInsertColumns(p.Tokens, x)
		if explicit {
			for _, c := range cols {
				p.RequestWriteCols[o][c] = true
			}
		}
	default:
	}
	return true
}

// hasConflictClause checks SQLite lexer tokens for REPLACE, INSERT OR <action>,
// UPDATE OR <action>, or top-level ON CONFLICT (upsert).
func hasConflictClause(tokens []string) bool {
	depth := 0
	for i := 0; i < len(tokens); i++ {
		tok := Fold(tokens[i])
		switch tok {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if tok == "replace" && i+1 < len(tokens) && Fold(tokens[i+1]) == "into" {
			return true
		}
		if (tok == "insert" || tok == "update") && i+1 < len(tokens) && Fold(tokens[i+1]) == "or" {
			return true
		}
		if tok == "on" && i+1 < len(tokens) && Fold(tokens[i+1]) == "conflict" {
			return true
		}
	}
	return false
}

// insertUsesSelect reports whether an INSERT statement uses a SELECT/WITH
// query source rather than VALUES or DEFAULT VALUES.
func insertUsesSelect(tokens []string) bool {
	depth := 0
	seenInsert := false
	for i := 0; i < len(tokens); i++ {
		tok := Fold(tokens[i])
		switch tok {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		if tok == "insert" {
			seenInsert = true
			continue
		}
		if !seenInsert {
			continue
		}
		if tok == "values" {
			return false
		}
		if tok == "select" {
			return true
		}
	}
	return false
}

// extractInsertColumns parses the explicit column list of an INSERT targeting
// table from SQLite lexer tokens: INSERT INTO [schema.]table [AS alias] (c1, c2).
// Returns (cols, true) when an explicit column list is present, or (nil, false)
// for positional INSERT or DEFAULT VALUES.
func extractInsertColumns(tokens []string, table string) ([]string, bool) {
	depth := 0
	for i := 0; i < len(tokens); i++ {
		tok := Fold(tokens[i])
		switch tok {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 || tok != "into" {
			continue
		}
		j := i + 1
		if j >= len(tokens) {
			return nil, false
		}
		// Optional schema.table qualification.
		if j+2 < len(tokens) && tokens[j+1] == "." {
			j += 2
		}
		if j >= len(tokens) || Identifier(tokens[j]) != table {
			continue
		}
		j++
		// Optional AS alias.
		if j+1 < len(tokens) && Fold(tokens[j]) == "as" {
			j += 2
		}
		if j >= len(tokens) || tokens[j] != "(" {
			return nil, false
		}
		j++
		var cols []string
		for j < len(tokens) && tokens[j] != ")" {
			if tokens[j] != "," {
				cols = append(cols, Identifier(tokens[j]))
			}
			j++
		}
		return cols, true
	}
	return nil, false
}

// checkRecordTargetDDL extends recordTarget to report schema_protected for
// ALTER TABLE / DROP TABLE on record relations when the request adapter is active.
func (a Policy) checkRecordTargetDDL(tokens []string) *Refusal {
	code, target, ok := a.recordTarget(tokens)
	if !ok {
		return nil
	}
	if a.requestAdapterActive() {
		return &Refusal{
			Code: code,
			RequestInvalid: &RequestInvalidError{
				Table:  target,
				Reason: ReasonSchemaProtected,
			},
		}
	}
	return &Refusal{Code: code, Records: true, Target: target}
}

// CheckTriggerSyntax is a helper to keep temp trigger creation admitted only on
// non-reserved temp tables.
func (a Policy) admitTempTrigger(v Action) bool {
	if !a.requestAdapterActive() {
		return false
	}
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	if db != "temp" && db != "" {
		return false
	}
	if a.Reserved(x) || a.ReservedRequestNames[x] {
		return false
	}
	if v.Code == sqlite.AuthCreateTempTrigger {
		if y == "" || a.Reserved(y) || a.ReservedRequestNames[y] || a.Objects[y].Kind == schema.Record {
			return false
		}
	}
	return true
}
