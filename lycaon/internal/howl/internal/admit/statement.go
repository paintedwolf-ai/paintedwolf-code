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
	"sync"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"modernc.org/sqlite"
)

type Object struct{ DB, Name string }
type Action struct {
	Code                   sqlite.AuthorizerActionCode
	X, Y, Database, Origin string
}
type Plan struct {
	Tokens             []string
	SQL                string
	Params             []string
	Explain            int
	Reads              map[Object]map[string]bool
	Writes             map[Object]bool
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
}

func (r *Refusal) Error() string { return fmt.Sprintf("managed SQLite refused operation %d", r.Code) }
func (a Policy) readOnlyViolation(v Action) bool {
	db := schema.Fold(v.Database)
	if v.Code == sqlite.AuthAlterTable {
		db = schema.Fold(v.X)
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
	Schemas  map[string]bool
	// Sourceless names attached schemas that bear no source relations, so
	// they never originate a graph read.
	Sourceless map[string]bool
	metadata   bool
}

func Identifier(token string) string {
	if len(token) < 2 {
		return schema.Fold(token)
	}
	q := token[:1]
	if q == "[" && token[len(token)-1:] == "]" {
		return schema.Fold(token[1 : len(token)-1])
	}
	if (q == "'" || q == "\"" || q == "\x60") && token[len(token)-1:] == q {
		return schema.Fold(strings.ReplaceAll(token[1:len(token)-1], q+q, q))
	}
	return schema.Fold(token)
}

func (a Policy) Reserved(name string) bool {
	name = schema.Fold(name)
	o := a.Objects[name]
	return o.Kind != 0 || strings.HasPrefix(name, "howl_") || strings.HasPrefix(name, "sqlite_") || strings.HasPrefix(name, "pragma_")
}

// CompileMetadata allows a standalone SELECT over one private projection.
// The host replaces its contents with the authorized schema before stepping.
func (a Policy) CompileMetadata(ctx context.Context, c *sql.Conn, text string, tokens []string) (*Plan, error) {
	if len(tokens) == 0 || schema.Fold(tokens[0]) != "select" {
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
	p := &Plan{SQL: text, Tokens: tokens, Reads: map[Object]map[string]bool{}, Writes: map[Object]bool{}, actions: map[Action]bool{}}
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
	var denied error
	err := sqlconn.Access(c, func(raw sqlconn.Control) error {
		if err := raw.RegisterAuthorizer(func(code sqlite.AuthorizerActionCode, x, y, db, origin string) sqlite.AuthorizerReturnCode {
			action := Action{code, x, y, db, origin}
			if !a.record(p, action) {
				denied = &Refusal{Code: code, ReadOnly: a.readOnlyViolation(action)}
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
		names[schema.Fold(name)] = true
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
	db, x, y := schema.Fold(v.Database), schema.Fold(v.X), schema.Fold(v.Y)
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
		// Every graph-bearing schema is a possible origin in that case.
		if db == "" && a.Objects[x].Kind == schema.Graph {
			for alias := range a.Schemas {
				if alias != "temp" && alias != schema.CatalogSchema && !a.Sourceless[alias] {
					p.read(Object{alias, x}, y)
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
		if a.Objects[x].Kind == schema.Intent || strings.HasPrefix(x, "howl_") || strings.HasPrefix(x, "sqlite_") || strings.HasPrefix(x, "pragma_") {
			return false
		}
		p.read(o, y)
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
		if a.Objects[x].Kind == schema.Intent {
			if db != "main" || a.ReadOnly || v.Code != sqlite.AuthInsert || v.Origin != "" || p.DDL {
				return false
			}
			p.Intent = x
			p.Writes[o] = true
			return true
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
