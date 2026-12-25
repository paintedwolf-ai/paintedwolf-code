// Package admit classifies SQLite operations at prepare time. Reprepare may
// use the same authority or less. No lexical test grants SQL authorization.
package admit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"modernc.org/sqlite"
)

type Object struct{ DB, Name string }
type Action struct {
	Code                   sqlite.AuthorizerActionCode
	X, Y, Database, Origin string
}
type Plan struct {
	Tokens  []string
	SQL     string
	Params  []string
	Explain int
	Reads   map[Object]map[string]bool
	Writes  map[Object]bool
	// ThroughView holds the objects a view read on the statement's behalf.
	ThroughView        map[Object]bool
	RequestWrites      map[Object]bool
	RequestWriteCols   map[Object]map[string]bool
	RequestForm        recordrelations.WriteFormKind
	Control, Savepoint string
	DDL                bool
	Intent             string
	actions            map[Action]bool
}

func (p *Plan) Persistent() bool {
	if p.Explain != 0 {
		return false
	}
	for o := range p.Writes {
		if o.DB == "main" {
			return true
		}
	}
	return false
}

func (p *Plan) Check(code sqlite.AuthorizerActionCode, x, y, db, origin string) sqlite.AuthorizerReturnCode {
	if p.actions[Action{code, x, y, db, origin}] {
		return sqlite.AuthorizerOK
	}
	return sqlite.AuthorizerDeny
}

type Refusal struct {
	Code     sqlite.AuthorizerActionCode
	ReadOnly bool
	// Records is set for a write to a record relation or into the records
	// database; Target names the object the statement tried to change.
	Records        bool
	Target         string
	NotAvailable   *recordrelations.NotAvailableError
	HostOwned      *recordrelations.HostOwnedError
	RequestInvalid *recordrelations.RequestInvalidError
}

func (r *Refusal) Error() string { return fmt.Sprintf("managed SQLite refused operation %d", r.Code) }
func (a Policy) readOnlyViolation(v Action) bool {
	db := Fold(v.Database)
	if v.Code == sqlite.AuthAlterTable {
		db = Fold(v.X)
	}
	if db == "temp" || db == "" || db == "main" && !a.ReadOnly {
		return false
	}
	return slices.Contains([]sqlite.AuthorizerActionCode{
		sqlite.AuthAlterTable, sqlite.AuthCreateIndex, sqlite.AuthDropIndex,
		sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete,
		sqlite.AuthCreateTable, sqlite.AuthDropTable, sqlite.AuthCreateView, sqlite.AuthDropView,
	}, v.Code)
}

type Policy struct {
	Objects  map[string]schema.Object
	ReadOnly bool
	// Records marks main as the records database, which holds no saved work.
	Records bool
	Schemas map[string]bool
	// Sourceless names attached schemas that bear no source relations, so
	// they never originate a graph read.
	Sourceless map[string]bool
	// Reach pins the actor's record-kind, execution-capability and command-scope
	// authority for this invocation. Nil means unrestricted (legacy callers).
	Reach *recordrelations.Reach
	// WritableRecords holds the record relations this invocation may write, by
	// folded name. Every other relation is read-only.
	WritableRecords map[string]recordrelations.Relation
	// RecordsSchemas tracks attached schema aliases bound to the records database.
	RecordsSchemas map[string]bool
	metadata       bool
}

// Fold implements SQLite's ASCII case-insensitive identifier comparison.
func Fold(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}
func Identifier(token string) string {
	if len(token) < 2 {
		return Fold(token)
	}
	q := token[:1]
	if q == "[" && token[len(token)-1:] == "]" {
		return Fold(token[1 : len(token)-1])
	}
	if (q == "'" || q == "\"" || q == "\x60") && token[len(token)-1:] == q {
		return Fold(strings.ReplaceAll(token[1:len(token)-1], q+q, q))
	}
	return Fold(token)
}

// Object returns the relation declared as name in schema db. The root and
// records databases may declare the same name; an empty db resolves main first,
// as SQLite does.
func (a Policy) Object(db, name string) schema.Object {
	root, record := a.Objects[name], a.Objects[schema.RecordsSchema+"."+name]
	if record.Kind != 0 && (a.Sourceless[db] || db == "" && (root.Kind == 0 || a.Sourceless["main"])) {
		return record
	}
	return root
}

// Record returns the record relation that schema db serves as name. A table
// someone saved under a relation's name is not one.
func (a Policy) Record(db, name string) (recordrelations.Relation, bool) {
	name = Fold(name)
	if a.Object(Fold(db), name).Kind != schema.Record {
		return recordrelations.Relation{}, false
	}
	return recordrelations.Lookup(name)
}

// MayRead decides whether the actor may read what schema db holds as name.
func (a Policy) MayRead(db, name string) (bool, *recordrelations.NotAvailableError) {
	if a.Reach == nil || db == "temp" || db == schema.CatalogSchema {
		return true, nil
	}
	if _, ok := a.Record(db, name); ok {
		return a.Reach.CanReadObject(Fold(name), !a.Sourceless[db])
	}
	return a.Reach.CanReadSaved(Fold(name), !a.Sourceless[db])
}

// Reserved reports a name saved and TEMP objects may not take. The records
// database holds no saved work, so its own relation names stay free elsewhere.
func (a Policy) Reserved(name string) bool {
	name = Fold(name)
	return a.Objects[name].Kind != 0 || strings.HasPrefix(name, "howl_") || strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "pragma_")
}

// CompileMetadata allows a standalone SELECT over one private projection.
// The host replaces its contents with the authorized schema before stepping.
func (a Policy) CompileMetadata(ctx context.Context, c *sql.Conn, text string, tokens []string) (*Plan, error) {
	if len(tokens) == 0 || Fold(tokens[0]) != "select" {
		return nil, errors.New("expected metadata SELECT")
	}
	a.metadata = true
	return a.Compile(ctx, c, text, tokens)
}

func (a Policy) Compile(ctx context.Context, c *sql.Conn, text string, tokens []string) (*Plan, error) {
	if len(tokens) == 0 || len(text) > sqlconn.MaxSQL {
		return nil, errors.New("invalid statement length")
	}
	verb := strings.ToUpper(tokens[0])
	p := &Plan{SQL: text, Tokens: tokens, Reads: map[Object]map[string]bool{}, Writes: map[Object]bool{}, ThroughView: map[Object]bool{}, actions: map[Action]bool{}}
	switch verb {
	case "CREATE", "ALTER", "DROP":
		p.DDL = true
	case "SELECT", "WITH", "VALUES", "INSERT", "UPDATE", "REPLACE", "DELETE", "BEGIN", "END", "COMMIT", "ROLLBACK", "SAVEPOINT", "RELEASE", "EXPLAIN", "PRAGMA":
	default:
		return nil, errors.New("unsupported managed statement")
	}
	// DDL causes implicit schema reads. Reject explicit references even in
	// unevaluated view bodies, CTAS subqueries and default expressions.
	if p.DDL {
		for _, t := range tokens {
			if strings.HasPrefix(Identifier(t), "sqlite_") {
				return nil, errors.New("reserved schema name")
			}
		}
	}
	if ref, err := a.checkRecordTargetDDL(ctx, c, tokens); err != nil {
		return nil, err
	} else if ref != nil {
		return nil, ref
	}
	var denied error
	var unqualified []Action
	err := sqlconn.Access(c, func(raw sqlconn.Control) error {
		if err := raw.RegisterAuthorizer(func(code sqlite.AuthorizerActionCode, x, y, db, origin string) sqlite.AuthorizerReturnCode {
			action := Action{code, x, y, db, origin}
			if db == "" && !a.metadata && a.needsSchema(action) {
				unqualified = append(unqualified, action)
				p.actions[action] = true
				return sqlite.AuthorizerOK
			}
			if denyErr := a.reachRefusal(action); denyErr != nil {
				denied = &Refusal{Code: code, NotAvailable: denyErr}
				return sqlite.AuthorizerDeny
			}
			if ref := a.checkRecordWriteRefusal(p, action); ref != nil {
				denied = ref
				return sqlite.AuthorizerDeny
			}
			if !a.record(p, action) {
				refusal := &Refusal{Code: code, ReadOnly: a.readOnlyViolation(action)}
				if target, ok := a.recordWrite(action); ok {
					refusal.Records, refusal.Target = true, target
				}
				denied = refusal
				return sqlite.AuthorizerDeny
			}
			p.actions[action] = true
			return sqlite.AuthorizerOK
		}); err != nil {
			return err
		}
		tail, _, explain, params, inspectErr := raw.Inspect(text)
		if err := raw.RegisterAuthorizer(nil); err != nil {
			return err
		}
		if denied != nil {
			return denied
		}
		if inspectErr != nil {
			return inspectErr
		}
		if tail != len(text) {
			return errors.New("unexpected SQL tail")
		}
		seen := map[string]bool{}
		for _, param := range params {
			if param == "" {
				continue
			}
			if len(param) < 2 || !strings.ContainsAny(param[:1], ":@$") || seen[param[1:]] {
				return errors.New("ambiguous or positional parameter")
			}
			seen[param[1:]] = true
		}
		p.Explain, p.Params = explain, params
		if explain != 0 {
			p.Control = ""
			p.Savepoint = ""
			p.Intent = ""
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := a.readUnqualified(ctx, c, p, unqualified); err != nil {
		return nil, err
	}
	return p, nil
}

// needsSchema reports whether only the schema of an unqualified read is still
// open. A PRAGMA that changes a setting does so while SQLite prepares it, so
// one that no schema would allow is refused at once.
func (a Policy) needsSchema(v Action) bool {
	return v.Code == sqlite.AuthRead || v.Code == sqlite.AuthPragma && a.pragma(Fold(v.X), Fold(v.Y), "")
}

func (a Policy) record(p *Plan, v Action) bool {
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	o := Object{db, x}
	if a.metadata {
		if v.Code == sqlite.AuthSelect {
			return v.Origin == ""
		}
		if v.Code == sqlite.AuthRead {
			return v.Origin == "" && (db == "temp" || db == "") && x == "howl_metadata"
		}
		return v.Code == sqlite.AuthFunction && allowedFunction(y, false)
	}
	switch v.Code {
	case sqlite.AuthSelect, sqlite.AuthRecursive:
		return true
	case sqlite.AuthTransaction:
		p.Control = v.X
		return true
	case sqlite.AuthSavepoint:
		p.Control = "SAVEPOINT " + v.X
		p.Savepoint = y
		return true
	case sqlite.AuthFunction:
		return allowedFunction(y, p.DDL)
	case sqlite.AuthPragma:
		if !a.pragma(x, y, db) {
			return false
		}
		p.read(Object{db, y}, "")
		return true
	case sqlite.AuthRead:
		if db == "" && v.Origin != "" && a.Objects[schema.CatalogSchema+"."+x].Kind == schema.Catalog {
			return false
		}
		if o.DB == schema.CatalogSchema {
			if v.Origin != "" || a.Objects[schema.CatalogSchema+"."+x].Kind != schema.Catalog {
				return false
			}
		} else if o.DB != "" && !a.Schemas[o.DB] {
			return false
		}
		if isSchema(x) {
			return p.DDL
		}
		if x == "sqlite_sequence" {
			return p.DDL
		}
		if a.Objects[x].Kind == schema.Intent || strings.HasPrefix(x, "howl_") || strings.HasPrefix(x, "sqlite_") || strings.HasPrefix(x, "pragma_") {
			return false
		}
		p.read(o, y)
		if v.Origin != "" {
			p.ThroughView[o] = true
		}
		return true
	case sqlite.AuthAlterTable:
		o = Object{x, y}
	case sqlite.AuthCreateIndex, sqlite.AuthCreateTempIndex, sqlite.AuthDropIndex, sqlite.AuthDropTempIndex:
		if a.Reserved(y) {
			return false
		}
		if strings.HasPrefix(x, "sqlite_autoindex_") {
			return p.DDL
		}
		p.Writes[Object{db, y}] = true
	case sqlite.AuthInsert, sqlite.AuthDelete, sqlite.AuthUpdate:
		if isSchema(x) || x == "sqlite_sequence" {
			return p.DDL && (db == "temp" || db == "main")
		}
		if a.recordRequestWrite(p, v) {
			return true
		}
		if a.Objects[x].Kind == schema.Intent {
			if db != "main" || a.ReadOnly || v.Code != sqlite.AuthInsert || v.Origin != "" || p.DDL {
				return false
			}
			p.Intent = x
			p.Writes[o] = true
			return true
		}
	case sqlite.AuthCreateTempTrigger, sqlite.AuthDropTempTrigger:
		if !a.admitTempTrigger(v) {
			return false
		}
		p.Writes[Object{"temp", x}] = true
		return true
	case sqlite.AuthCreateTable, sqlite.AuthCreateTempTable, sqlite.AuthDropTable, sqlite.AuthDropTempTable, sqlite.AuthCreateView, sqlite.AuthCreateTempView, sqlite.AuthDropView, sqlite.AuthDropTempView:
		if x == "sqlite_sequence" && v.Code == sqlite.AuthCreateTable {
			return p.DDL
		}
	case sqlite.AuthReindex:
		return p.DDL && !a.Reserved(x)
	default:
		return false
	}
	if a.Reserved(o.Name) || !(o.DB == "temp" || o.DB == "main" && !a.ReadOnly) {
		return false
	}
	p.Writes[o] = true
	return true
}

func isSchema(name string) bool {
	switch name {
	case "sqlite_master", "sqlite_schema", "sqlite_temp_master", "sqlite_temp_schema":
		return true
	}
	return false
}
func (a Policy) pragma(name, arg, db string) bool {
	if arg == "" || strings.HasPrefix(arg, "howl_") || strings.HasPrefix(arg, "sqlite_") || db != "" && !a.Schemas[db] {
		return false
	}
	switch name {
	case "table_info", "table_xinfo", "index_list", "index_info":
		return true
	}
	return false
}
func allowedFunction(name string, ddl bool) bool {
	return hardening.FunctionAllowed(name, ddl)
}

func (p *Plan) read(o Object, y string) {
	if p.Reads[o] == nil {
		p.Reads[o] = map[string]bool{}
	}
	p.Reads[o][y] = true
}

// recordTarget reads the table named by ALTER TABLE or DROP TABLE. SQLite
// refuses a column change on a virtual table before authorizing it, and a drop
// from an attached peer first touches that peer's schema table, so the
// statement grammar decides whether the target is a record relation.
func (a Policy) recordTarget(ctx context.Context, c *sql.Conn, tokens []string) (sqlite.AuthorizerActionCode, string, bool, error) {
	if len(tokens) < 3 || Fold(tokens[1]) != "table" {
		return 0, "", false, nil
	}
	var code sqlite.AuthorizerActionCode
	rest := tokens[2:]
	switch Fold(tokens[0]) {
	case "alter":
		code = sqlite.AuthAlterTable
	case "drop":
		code = sqlite.AuthDropTable
		if len(rest) > 2 && Fold(rest[0]) == "if" && Fold(rest[1]) == "exists" {
			rest = rest[2:]
		}
	default:
		return 0, "", false, nil
	}
	var db string
	if len(rest) > 2 && rest[1] == "." {
		db, rest = Identifier(rest[0]), rest[2:]
	}
	if len(rest) == 0 {
		return 0, "", false, nil
	}
	name := Identifier(rest[0])
	if db == "" && a.Object("", name).Kind == schema.Record {
		var err error
		if db, err = a.Holder(ctx, c, name); err != nil {
			return 0, "", false, err
		}
	}
	if a.Object(db, name).Kind != schema.Record {
		return 0, "", false, nil
	}
	return code, name, true, nil
}

// recordWrite reports a refused change to a record relation, or a persistent
// change into the records database, and the object it named.
func (a Policy) recordWrite(v Action) (string, bool) {
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	switch v.Code {
	case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete, sqlite.AuthDropTable, sqlite.AuthDropVTable:
	case sqlite.AuthAlterTable:
		db, x = x, y
	case sqlite.AuthCreateIndex, sqlite.AuthDropIndex:
		x = y
	case sqlite.AuthCreateTable, sqlite.AuthCreateView, sqlite.AuthDropView:
		if a.Records && db == "main" {
			return x, true
		}
		return "", false
	default:
		return "", false
	}
	if a.Object(db, x).Kind == schema.Record || a.Records && db == "main" {
		return x, true
	}
	return "", false
}

// reachRefusal checks per-relation reach and producer-starting execution
// capabilities on every AuthRead and metadata PRAGMA. Because SQLite fires
// AuthRead for every underlying table through views, joins, subqueries, TEMP
// objects and saved views, this check is automatically recursive.
func (a Policy) reachRefusal(v Action) *recordrelations.NotAvailableError {
	if a.Reach == nil || a.metadata {
		return nil
	}
	db, x, y := Fold(v.Database), Fold(v.X), Fold(v.Y)
	var target string
	switch v.Code {
	case sqlite.AuthRead:
		target = x
	case sqlite.AuthPragma:
		if !a.pragma(x, y, db) {
			return nil
		}
		target = y
	default:
		return nil
	}
	if db == "temp" || db == schema.CatalogSchema || isSchema(target) || target == "sqlite_sequence" || strings.HasPrefix(target, "howl_") || strings.HasPrefix(target, "sqlite_") || strings.HasPrefix(target, "pragma_") {
		return nil
	}
	if !a.Schemas[db] {
		return nil
	}
	if allowed, err := a.MayRead(db, target); !allowed {
		return err
	}
	return nil
}
