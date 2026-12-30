// Package admit classifies SQLite operations at prepare time. Reprepare may
// use the same authority or less. No lexical test grants SQL authorization.
package admit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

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
	Control, Savepoint string
	DDL                bool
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

// NewObjectName returns only the object being named, never an existing
// table also written by CREATE INDEX. SQLite reports the old name for ALTER.
func (p *Plan) NewObjectName() string {
	if !p.DDL {
		return ""
	}
	create := []sqlite.AuthorizerActionCode{
		sqlite.AuthCreateTable, sqlite.AuthCreateTempTable, sqlite.AuthCreateView, sqlite.AuthCreateTempView,
		sqlite.AuthCreateIndex, sqlite.AuthCreateTempIndex,
	}
	for a := range p.actions {
		if a.Code == sqlite.AuthAlterTable {
			return p.RenamedTable()
		}
		if slices.Contains(create, a.Code) && p.Writes[Object{Fold(a.Database), Fold(a.X)}] {
			return Fold(a.X)
		}
	}
	return ""
}

func (p *Plan) RenamedTable() string {
	t := p.Tokens
	if len(t) > 0 && t[len(t)-1] == ";" {
		t = t[:len(t)-1]
	}
	n := len(t)
	if (n == 6 || n == 8 && t[3] == ".") && Fold(t[0]) == "alter" && Fold(t[1]) == "table" &&
		Fold(t[n-3]) == "rename" && Fold(t[n-2]) == "to" {
		return Identifier(t[n-1])
	}
	return ""
}

// Calls reports whether the statement calls the named function.
func (p *Plan) Calls(name string) bool {
	for a := range p.actions {
		if a.Code == sqlite.AuthFunction && Fold(a.Y) == name {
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
	Records      bool
	Target       string
	Database     string
	NotAvailable *recordrelations.NotAvailableError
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
	return slices.Contains(WriteActions(), v.Code)
}

// writeActions are the authorizer actions that change a persistent
// database. A read-only policy refuses exactly these as read-only.
var writeActions = [...]sqlite.AuthorizerActionCode{
	sqlite.AuthAlterTable, sqlite.AuthCreateIndex, sqlite.AuthDropIndex,
	sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete,
	sqlite.AuthCreateTable, sqlite.AuthDropTable, sqlite.AuthCreateView, sqlite.AuthDropView,
	sqlite.AuthCreateTrigger, sqlite.AuthDropTrigger,
}

// WriteActions returns a copy of the authorizer actions that change a
// persistent database. A read-only policy refuses exactly these as read-only.
func WriteActions() []sqlite.AuthorizerActionCode {
	return slices.Clone(writeActions[:])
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
	Reach    *recordrelations.Reach
	metadata bool
	// saved maps a name only the records database declares to the schema whose
	// own table or view of that name an unqualified use means.
	saved map[string]string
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
	db = a.schemaOf(db, name)
	root, record := a.Objects[name], a.Objects[schema.RecordsSchema+"."+name]
	if record.Kind != 0 && (a.Sourceless[db] || db == "" && (root.Kind == 0 || a.Sourceless["main"])) {
		return record
	}
	return root
}

// schemaOf returns db, or for an unqualified name the schema of the saved or
// TEMP object that SQLite finds before the records database.
func (a Policy) schemaOf(db, name string) string {
	if db == "" {
		return a.saved[name]
	}
	return db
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

// findSaved returns the objects a program made under the name of a relation only
// the records database declares, where an unqualified use means them. A table or
// view is the row that names itself; an index or trigger names its table.
func (a Policy) findSaved(ctx context.Context, c *sql.Conn) (found map[string]string, err error) {
	if !slices.Contains(slices.Collect(maps.Values(a.Sourceless)), true) {
		return nil, nil
	}
	databases, err := a.beforeRecords(ctx, c)
	if err != nil || len(databases) == 0 {
		return nil, err
	}
	parts, places := make([]string, len(databases)), make([]any, len(databases))
	for i, db := range databases {
		parts[i] = `SELECT ?,name FROM "` + strings.ReplaceAll(db, `"`, `""`) + `".sqlite_schema WHERE name=tbl_name`
		places[i] = i
	}
	rows, err := c.QueryContext(ctx, strings.Join(parts, " UNION ALL ")+" ORDER BY 1", places...)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	found = map[string]string{}
	for rows.Next() {
		var at int
		var name string
		if err := rows.Scan(&at, &name); err != nil {
			return nil, err
		}
		name = Fold(name)
		if found[name] == "" && a.Objects[schema.RecordsSchema+"."+name].Kind == schema.Record && a.Objects[name].Kind == 0 {
			found[name] = databases[at]
		}
	}
	return found, rows.Err()
}

// beforeRecords lists the databases in which SQLite looks an unqualified name
// up before it reaches the records database: TEMP, main, then the attached ones
// in the order of their attachment.
func (a Policy) beforeRecords(ctx context.Context, c *sql.Conn) (out []string, err error) {
	rows, err := c.QueryContext(ctx, "PRAGMA database_list")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	out = []string{"temp"}
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return nil, err
		}
		if name = Fold(name); a.Sourceless[name] {
			break
		}
		if name != "temp" {
			out = append(out, name)
		}
	}
	return out, rows.Err()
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
	var err error
	if a.saved, err = a.findSaved(ctx, c); err != nil {
		return nil, err
	}
	if code, target, ok := a.recordTarget(tokens); ok {
		return nil, &Refusal{Code: code, Records: true, Target: target}
	}
	var denied error
	err = sqlconn.Access(c, func(raw sqlconn.Control) error {
		if err := raw.RegisterAuthorizer(func(code sqlite.AuthorizerActionCode, x, y, db, origin string) sqlite.AuthorizerReturnCode {
			action := Action{code, x, y, db, origin}
			resolved := action
			switch code {
			case sqlite.AuthRead:
				resolved.Database = a.schemaOf(db, Fold(x))
			case sqlite.AuthPragma:
				resolved.Database = a.schemaOf(db, Fold(y))
			default: // Only reads and pragmas can leave the schema open.
			}
			if denyErr := a.reachRefusal(resolved); denyErr != nil {
				denied = &Refusal{Code: code, Database: resolved.Database, NotAvailable: denyErr}
				return sqlite.AuthorizerDeny
			}
			if !a.record(p, resolved) {
				refusal := &Refusal{Code: code, ReadOnly: a.readOnlyViolation(resolved)}
				if target, ok := a.recordWrite(resolved); ok {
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
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if err := a.refuseModules(ctx, c, p); err != nil {
		return nil, err
	}
	return p, nil
}

// suppliedModules names the tables SQLite supplies itself. The driver fixes the
// list, so it is read once, on a connection of its own.
var suppliedModules = sync.OnceValues(func() (names map[string]bool, err error) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	rows, err := db.QueryContext(context.Background(), "SELECT DISTINCT name FROM pragma_module_list")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	names = map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names[Fold(name)] = true
	}
	return names, rows.Err()
})

// refuseModules refuses supplied tables such as dbstat, which describes host
// tables. They are in no schema, so the agent may also have made a table of the
// same name. Only that rare case looks at the schema, because looking takes a
// read lock that an open transaction keeps.
func (a Policy) refuseModules(ctx context.Context, c *sql.Conn, p *Plan) error {
	supplied, err := suppliedModules()
	if err != nil {
		return err
	}
	for o := range p.Reads {
		if o.DB == schema.CatalogSchema || a.Objects[o.Name].Kind != 0 || !supplied[o.Name] || hardening.ModuleAllowed(o.Name) {
			continue
		}
		var made bool
		if err := c.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_table_list WHERE name=?1 COLLATE NOCASE AND ?2 IN ('',schema))", o.Name, o.DB).Scan(&made); err != nil {
			return err
		}
		if !made {
			return &Refusal{Code: sqlite.AuthRead}
		}
	}
	return nil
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
		// SQLite sometimes omits the schema for count(*) or EXISTS.
		// Every graph-bearing schema is a possible origin for graph tables,
		// and every schema except temp and the catalog (including sourceless records
		// databases) is a possible origin for record relations.
		if kind := a.Object("", x).Kind; db == "" && (kind == schema.Graph || kind == schema.Record) {
			for alias := range a.Schemas {
				if alias == "temp" || alias == schema.CatalogSchema {
					continue
				}
				if a.Object(alias, x).Records != a.Sourceless[alias] {
					continue
				}
				p.read(Object{alias, x}, y)
				if v.Origin != "" {
					p.ThroughView[Object{alias, x}] = true
				}
			}
			return true
		}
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
		if strings.HasPrefix(x, "howl_") || strings.HasPrefix(x, "sqlite_") || strings.HasPrefix(x, "pragma_") {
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
	case sqlite.AuthCreateTrigger, sqlite.AuthCreateTempTrigger, sqlite.AuthDropTrigger, sqlite.AuthDropTempTrigger:
		// The body is judged each time it runs: its actions arrive with the
		// trigger's name as their origin, under the same rules.
		if a.Reserved(y) {
			return false
		}
		p.Writes[Object{db, y}] = true
	case sqlite.AuthInsert, sqlite.AuthDelete, sqlite.AuthUpdate:
		if isSchema(x) || x == "sqlite_sequence" {
			return p.DDL && (db == "temp" || db == "main")
		}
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
func (a Policy) recordTarget(tokens []string) (sqlite.AuthorizerActionCode, string, bool) {
	if len(tokens) < 3 || Fold(tokens[1]) != "table" {
		return 0, "", false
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
	if a.Object(db, name).Kind != schema.Record {
		return 0, "", false
	}
	return code, name, true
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
	if db != "" {
		if !a.Schemas[db] {
			return nil
		}
		if allowed, err := a.MayRead(db, target); !allowed {
			return err
		}
		return nil
	}
	// Unqualified AuthRead: check every bound schema except temp and the catalog that can hold target.
	for alias := range a.Schemas {
		if alias == "temp" || alias == schema.CatalogSchema {
			continue
		}
		isRootDB := !a.Sourceless[alias]
		obj := a.Object(alias, target)
		if a.Object("", target).Kind == schema.Record && (obj.Kind != schema.Record || obj.Records == isRootDB) {
			continue
		}
		if !isRootDB && obj.Kind != schema.Record {
			continue
		}
		if allowed, err := a.MayRead(alias, target); !allowed {
			return err
		}
	}
	return nil
}
