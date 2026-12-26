package admit

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
)

// HasRequestWrites reports whether the compiled plan stages one or more
// host-request mutations against writable record relations.
func (p *Plan) HasRequestWrites() bool {
	return p != nil && p.Explain == 0 && len(p.RequestWrites) > 0
}

func (a Policy) isRecordsSchema(db string) bool {
	db = Fold(db)
	if a.Records && db == "main" {
		return true
	}
	return a.RecordsSchemas[db]
}

func (a Policy) writable(db, name string) (recordrelations.Relation, bool) {
	if db != "" && !a.isRecordsSchema(db) {
		return recordrelations.Relation{}, false
	}
	rel, ok := a.WritableRecords[Fold(name)]
	return rel, ok
}

func schemaProtected(code sqlite.AuthorizerActionCode, table, trigger string) *Refusal {
	return &Refusal{Code: code, RequestInvalid: &recordrelations.RequestInvalidError{Table: table, Reason: string(recordrelations.ReasonSchemaProtected), Trigger: trigger}}
}

// checkRecordWriteRefusal refuses what a connection that may write record
// relations must not do to them. Other connections cannot write them at all.
func (a Policy) checkRecordWriteRefusal(p *Plan, v Action) *Refusal {
	if len(a.WritableRecords) == 0 || a.metadata {
		return nil
	}
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	if ref := a.checkProtectedDDL(v, db, x, y); ref != nil {
		return ref
	}
	switch v.Code {
	case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
		rel, ok := a.writable(db, x)
		// A trigger never writes a record relation.
		if v.Origin != "" && (ok || a.Object(db, x).Kind == schema.Record) {
			return schemaProtected(v.Code, x, v.Origin)
		}
		if ok {
			return a.checkRequestDML(p, v, rel, db, x, y)
		}
	default:
	}
	return nil
}

func (a Policy) checkProtectedDDL(v Action, db, x, y string) *Refusal {
	var schemaName, target string
	switch v.Code {
	case sqlite.AuthCreateTable, sqlite.AuthCreateView:
		if a.isRecordsSchema(db) {
			return schemaProtected(v.Code, x, "")
		}
		return nil
	case sqlite.AuthDropTable, sqlite.AuthDropVTable, sqlite.AuthDropView, sqlite.AuthDropTrigger:
		schemaName, target = db, x
	case sqlite.AuthCreateTrigger, sqlite.AuthCreateTempTrigger, sqlite.AuthCreateIndex, sqlite.AuthDropIndex:
		schemaName, target = db, y
	case sqlite.AuthAlterTable:
		schemaName, target = x, y
	default:
		return nil
	}
	if a.isRecordsSchema(schemaName) || a.Object(schemaName, target).Kind == schema.Record {
		return schemaProtected(v.Code, target, "")
	}
	return nil
}

// checkRequestDML checks a statement's shape against the relation's write
// declaration. Each row is authorized again with its values when it is staged.
func (a Policy) checkRequestDML(p *Plan, v Action, rel recordrelations.Relation, db, table, col string) *Refusal {
	var cols []string
	switch v.Code {
	case sqlite.AuthDelete:
		p.RequestForm = recordrelations.WriteFormDelete
	case sqlite.AuthUpdate:
		// SQLite reports one column at a time. Refuse a host column
		// immediately, but judge the form only after the last callback.
		p.RequestForm = recordrelations.WriteFormUpdate
		if !rel.Write.IsHostColumn(col) {
			return nil
		}
		cols = []string{col}
	default:
		p.RequestForm = recordrelations.WriteFormInsert
		if insertUsesSelect(p.Tokens) {
			p.RequestForm = recordrelations.WriteFormInsertSelect
		}
		cols = a.insertColumns(p.Tokens, db, table)
	}
	return p.checkRequestShape(v.Code, rel, cols)
}

func (a Policy) checkRequestUpdates(p *Plan) *Refusal {
	if p.RequestForm != recordrelations.WriteFormUpdate {
		return nil
	}
	for obj, columns := range p.RequestWriteCols {
		rel := a.WritableRecords[obj.Name]
		if ref := p.checkRequestShape(sqlite.AuthUpdate, rel, slices.Sorted(maps.Keys(columns))); ref != nil {
			return ref
		}
	}
	return nil
}

func (p *Plan) checkRequestShape(code sqlite.AuthorizerActionCode, rel recordrelations.Relation, cols []string) *Refusal {
	err := rel.Write.CheckStatement(rel.Name, p.RequestForm, cols, hasConflictClause(p.Tokens))
	var hostOwned *recordrelations.HostOwnedError
	var invalid *recordrelations.RequestInvalidError
	switch {
	case errors.As(err, &hostOwned):
		return &Refusal{Code: code, HostOwned: hostOwned}
	case errors.As(err, &invalid):
		return &Refusal{Code: code, RequestInvalid: invalid}
	}
	return nil
}

// insertColumns lists the columns an INSERT names. One without a column list
// names every visible column.
func (a Policy) insertColumns(tokens []string, db, table string) []string {
	cols, explicit := extractInsertColumns(tokens, table)
	if explicit || insertsDefaults(tokens) {
		return cols
	}
	for _, c := range a.Object(db, table).Columns {
		if !c.Hidden {
			cols = append(cols, c.Name)
		}
	}
	return cols
}

// recordRequestWrite collects a writable record-relation mutation on p.
func (a Policy) recordRequestWrite(p *Plan, v Action) bool {
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	if _, ok := a.writable(db, x); !ok {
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
		for _, c := range a.insertColumns(p.Tokens, db, x) {
			p.RequestWriteCols[o][c] = true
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

// insertsDefaults reports whether an INSERT ends in DEFAULT VALUES.
func insertsDefaults(tokens []string) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if Fold(tokens[i]) == "default" && Fold(tokens[i+1]) == "values" {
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

// checkRecordTargetDDL refuses ALTER TABLE and DROP TABLE on a record relation.
// It reports a protected schema when some relations are writable.
func (a Policy) checkRecordTargetDDL(ctx context.Context, c *sql.Conn, tokens []string) (*Refusal, error) {
	code, target, ok, err := a.recordTarget(ctx, c, tokens)
	if err != nil || !ok {
		return nil, err
	}
	if len(a.WritableRecords) > 0 {
		return schemaProtected(code, target, ""), nil
	}
	return &Refusal{Code: code, Records: true, Target: target}, nil
}

// admitTempTrigger admits a temp trigger only on a temp table that is not
// reserved.
func (a Policy) admitTempTrigger(v Action) bool {
	if len(a.WritableRecords) == 0 {
		return false
	}
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	if db != "temp" && db != "" {
		return false
	}
	if a.Reserved(x) {
		return false
	}
	if v.Code == sqlite.AuthCreateTempTrigger {
		if y == "" || a.Reserved(y) {
			return false
		}
	}
	return true
}
