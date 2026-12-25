// Package schema derives logical metadata and the physical layout from
// one SQLite reference schema. No source lease is needed to inspect it.
package schema

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"modernc.org/sqlite"
)

const Version = relation.SchemaVersion

//go:embed schema.sql
var ddl string

// SQLite keeps comments inside a statement as its queryable text, so the
// generator's region markers are left out of the reference.
var reference = regexp.MustCompile(`\n-- codegen:\S+:(?:start|end)\n`).ReplaceAllString(ddl, "")

// Reference is executable with stock SQLite on an empty connection.
func Reference() string { return reference }

func Digest() string { return fmt.Sprintf("%x", sha256.Sum256([]byte(Reference()))) }

// CatalogSchema is the attached schema that holds catalog relations,
// GraphModule is the virtual table module behind graph relations,
// RecordModule is the virtual table module behind record relations, and
// RecordsSchema is the schema this reference uses for the records database.
// Inside the records database its relations live in main.
const (
	CatalogSchema = "catalog"
	GraphModule   = hardening.GraphModule
	RecordModule  = hardening.RecordModule
	RecordsSchema = "records"
)

type Kind uint8

const (
	Graph Kind = iota + 1
	View
	Index
	Catalog
	Intent
	Record
)

// IntentTable declares one host-owned request table in the workspace schema.
// All staged exclusions, provenance requirements, and schema classification
// derive from this single typed inventory.
type IntentTable struct {
	Name             string
	RequiresSnapshot bool
}

var intentTables = []IntentTable{
	{Name: "rename_requests", RequiresSnapshot: true},
	{Name: "retarget_requests", RequiresSnapshot: true},
	{Name: "apply_requests", RequiresSnapshot: false},
}

// IntentTables returns a copy of the declared host-owned intent tables.
func IntentTables() []IntentTable { return slices.Clone(intentTables) }

// Fold implements SQLite's ASCII case-insensitive identifier comparison,
// preserving all whitespace and non-ASCII bytes.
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

// IsIntentTable reports whether name is a declared host-owned intent table
// under SQLite's ASCII identifier folding (quoted whitespace preserved).
func IsIntentTable(name string) bool {
	folded := Fold(name)
	for _, t := range IntentTables() {
		if folded == t.Name {
			return true
		}
	}
	return false
}

// IntentRequiresSnapshot reports whether the named intent table requires a
// snapshot dependency in its selection.
func IntentRequiresSnapshot(name string) bool {
	folded := Fold(name)
	for _, t := range IntentTables() {
		if folded == t.Name {
			return t.RequiresSnapshot
		}
	}
	return false
}

type Column struct {
	Name, Type string
	Required   bool
	Key        int
	// Hidden columns carry table-valued arguments of a record relation.
	Hidden bool
	domain map[any]bool
}
type Object struct {
	Name, Owner string
	Kind        Kind
	SQL         string
	Columns     []Column
	// Records marks a relation of the records database.
	Records bool
	unique  [][]int
}

func (obj Object) Qualified() string {
	switch {
	case obj.Kind == Catalog:
		return CatalogSchema + "." + obj.Name
	case obj.Records:
		return RecordsSchema + "." + obj.Name
	}
	return obj.Name
}
func (obj Object) Position(name string) int {
	for i, c := range obj.Columns {
		if c.Name == name {
			return i
		}
	}
	return -1
}
func (obj Object) PhysicalSQL() string {
	switch obj.Kind {
	case Graph:
		return "CREATE VIRTUAL TABLE " + obj.Name + " USING " + GraphModule
	case Record:
		return "CREATE VIRTUAL TABLE " + obj.Name + " USING " + RecordModule
	case Index:
		return "" // Logical lookups live in the virtual table module.
	case Catalog:
		return strings.Replace(obj.SQL, "CREATE TABLE ", "CREATE TABLE "+CatalogSchema+".", 1)
	default:
		return obj.SQL
	}
}

var manifest = sync.OnceValues(inspect)

// Objects returns a private copy of the root database objects in creation order.
func Objects() ([]Object, error) {
	return copyObjects(func(o Object) bool { return !o.Records })
}

// Records returns a private copy of the records database relations.
func Records() ([]Object, error) {
	return copyObjects(func(o Object) bool { return o.Records })
}

func copyObjects(keep func(Object) bool) ([]Object, error) {
	objects, err := manifest()
	if err != nil {
		return nil, err
	}
	var out []Object
	for _, o := range objects {
		if keep(o) {
			o.Columns = append([]Column(nil), o.Columns...)
			out = append(out, o)
		}
	}
	return out, nil
}
func inspect() ([]Object, error) {
	ctx := context.Background()
	db, c, err := sqlconn.Open(ctx, &sqlite.Driver{}, ":memory:")
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	defer func() { _ = c.Close() }()
	if _, err = c.ExecContext(ctx, Reference()); err != nil {
		return nil, fmt.Errorf("compile reference schema: %w", err)
	}
	var out []Object
	for _, namespace := range []string{"main", CatalogSchema, RecordsSchema} {
		objects, err := readObjects(ctx, c, namespace)
		if err != nil {
			return nil, err
		}
		out = append(out, objects...)
	}
	return out, nil
}
func readObjects(ctx context.Context, c *sql.Conn, namespace string) ([]Object, error) {
	const fields = "SELECT type,name,tbl_name,sql FROM "
	const visible = ".sqlite_schema WHERE sql IS NOT NULL ORDER BY rowid"
	var query string
	switch namespace {
	case "main":
		query = fields + "main" + visible
	case CatalogSchema:
		query = fields + CatalogSchema + visible
	case RecordsSchema:
		query = fields + RecordsSchema + visible
	default:
		return nil, fmt.Errorf("unexpected schema %q", namespace)
	}
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Object
	for rows.Next() {
		var obj Object
		var typ string
		if err := rows.Scan(&typ, &obj.Name, &obj.Owner, &obj.SQL); err != nil {
			return nil, err
		}
		switch {
		case typ == "index":
			obj.Kind = Index
		case typ == "view":
			obj.Kind = View
		case namespace == CatalogSchema:
			obj.Kind = Catalog
		case namespace == RecordsSchema && typ == "table":
			obj.Kind, obj.Records = Record, true
		case typ == "table" && isRootRecord(obj.Name):
			obj.Kind = Record
		case IsIntentTable(obj.Name):
			obj.Kind = Intent
		case typ == "table":
			obj.Kind = Graph
		default:
			return nil, fmt.Errorf("unsupported schema object %s", obj.Name)
		}
		out = append(out, obj)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, obj := range out {
		if obj.Kind == Index {
			continue
		}
		cols, err := columns(ctx, c, namespace, obj.Name)
		if err != nil {
			return nil, err
		}
		out[i].Columns = cols
		if obj.Kind == Graph || obj.Kind == Record {
			if err := out[i].constraints(ctx, c); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}
func columns(ctx context.Context, c *sql.Conn, namespace, table string) ([]Column, error) {
	rows, err := c.QueryContext(ctx, `SELECT name,type,"notnull",pk FROM pragma_table_xinfo(?,?) ORDER BY cid`, table, namespace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cols []Column
	for rows.Next() {
		var col Column
		if err := rows.Scan(&col.Name, &col.Type, &col.Required, &col.Key); err != nil {
			return nil, err
		}
		col.Type, col.Hidden = strings.CutSuffix(col.Type, " HIDDEN")
		cols = append(cols, col)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("empty relation %s", table)
	}
	return cols, nil
}

// isRootRecord reports a root database relation the record catalog declares.
func isRootRecord(name string) bool {
	r, ok := recordrelations.Lookup(name)
	return ok && r.Database == recordrelations.RootDatabase
}
