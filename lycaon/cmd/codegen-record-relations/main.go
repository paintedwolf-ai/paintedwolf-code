// Command codegen-record-relations joins the platform relation catalog
// (tools/record-relations.yaml) with the product DDL and emits the compiled
// catalog, one typed row per relation and one reader slot per relation.
package main

import (
	"bytes"
	"context"
	"database/sql"
	"flag"
	"fmt"
	"go/format"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	_ "modernc.org/sqlite"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("codegen-record-relations", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	outGo := flags.String("out-go", "", "output path for relations.generated.go")
	check := flags.Bool("check", false, "exit 1 if output is stale")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *outGo == "" {
		return fmt.Errorf("--out-go is required")
	}
	catalog, err := recordrelations.Load()
	if err != nil {
		return err
	}
	vocab, err := vocabulary()
	if err != nil {
		return err
	}
	tables, err := readTables(schema.Reference(), catalog)
	if err != nil {
		return err
	}
	relations, err := recordrelations.Close(catalog, tables, vocab)
	if err != nil {
		return err
	}
	body, err := render(relations, tables)
	if err != nil {
		return err
	}
	if *check {
		existing, err := os.ReadFile(*outGo) // #nosec G304 -- path from Taskfile
		if err != nil || !bytes.Equal(existing, body) {
			return fmt.Errorf("stale %s — run ./task codegen:record-relations", *outGo)
		}
		_, err = fmt.Fprintln(stdout, "record-relations codegen OK")
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*outGo), 0o750); err != nil {
		return err
	}
	if err := os.WriteFile(*outGo, body, 0o600); err != nil { // #nosec G306 -- generated artifact
		return err
	}
	_, err = fmt.Fprintln(stdout, "wrote", *outGo)
	return err
}

func vocabulary() (recordrelations.Vocabulary, error) {
	tools, err := nativemanifest.Load()
	if err != nil {
		return recordrelations.Vocabulary{}, err
	}
	binding, err := evidence.LoadBinding()
	if err != nil {
		return recordrelations.Vocabulary{}, err
	}
	v := recordrelations.Vocabulary{Owners: map[string]bool{}, EvidenceKinds: map[string]bool{}}
	for _, owner := range tools.Owner {
		v.Owners[owner] = true
	}
	for kind := range binding.KindShapeMap() {
		v.EvidenceKinds[kind] = true
	}
	return v, nil
}

// readTables loads the DDL in stock SQLite. Tables in the records schema and
// main tables the catalog names are record relations.
func readTables(ddl string, catalog recordrelations.Catalog) (map[recordrelations.Name]recordrelations.Table, error) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, ddl); err != nil {
		return nil, fmt.Errorf("load DDL: %w", err)
	}
	out := map[recordrelations.Name]recordrelations.Table{}
	for _, ns := range []struct {
		schema, tables string
		database       recordrelations.Database
	}{{"main", mainTables, recordrelations.RootDatabase}, {schema.RecordsSchema, recordsTables, recordrelations.RecordsDatabase}} {
		names, err := tableNames(ctx, db, ns.tables)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			if _, ok := catalog.Relations[recordrelations.Name(name)]; ns.database == recordrelations.RootDatabase && !ok {
				continue
			}
			cols, err := tableColumns(ctx, db, name, ns.schema)
			if err != nil {
				return nil, err
			}
			out[recordrelations.Name(name)] = recordrelations.Table{Database: ns.database, Columns: cols}
		}
	}
	return out, nil
}

// The table listings in DDL order, one per namespace the DDL declares.
const (
	mainTables    = "SELECT name FROM main.sqlite_schema WHERE type='table' ORDER BY rowid"
	recordsTables = "SELECT name FROM " + schema.RecordsSchema + ".sqlite_schema WHERE type='table' ORDER BY rowid"
)

func tableNames(ctx context.Context, db *sql.DB, query string) ([]string, error) {
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func tableColumns(ctx context.Context, db *sql.DB, table, namespace string) ([]recordrelations.Column, error) {
	rows, err := db.QueryContext(ctx, `SELECT name,type,"notnull" FROM pragma_table_xinfo(?,?) ORDER BY cid`, table, namespace)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cols []recordrelations.Column
	for rows.Next() {
		var c recordrelations.Column
		var typ string
		if err := rows.Scan(&c.Name, &typ, &c.Required); err != nil {
			return nil, err
		}
		c.Type, c.Hidden = strings.CutSuffix(typ, " HIDDEN")
		cols = append(cols, c)
	}
	return cols, rows.Err()
}

func kinds(values []recordrelations.Kind) string {
	names := make([]string, len(values))
	for i, k := range values {
		names[i] = string(k)
	}
	return strings.Replace(strs(names), "[]string", "[]Kind", 1)
}

func render(relations []recordrelations.Relation, tables map[recordrelations.Name]recordrelations.Table) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by codegen-record-relations. DO NOT EDIT.\n\n")
	b.WriteString("package recordrelations\n\nimport \"context\"\n\n")
	b.WriteString("// Relation names, one per catalog entry.\nconst (\n")
	for _, r := range relations {
		fmt.Fprintf(&b, "\t%s Name = %q\n", ident(string(r.Name)), r.Name)
	}
	b.WriteString(")\n\nvar compiled = []Relation{\n")
	for _, r := range relations {
		pattern, watchSuffix := "", ""
		if r.Pattern != "" {
			pattern = fmt.Sprintf(", Pattern: %q", r.Pattern)
		}
		if r.Watch != nil {
			watchSuffix = ", Watch: " + renderWatch(r.Watch)
		}
		fmt.Fprintf(&b, "\t{Name: %s, Database: %q, Kind: %q, FurtherKinds: %s, Owner: %q, ExecutionCapability: %q, Evidence: Evidence{Kind: %q, Identity: %s, Content: %s}, Untrusted: %s, Persistable: %t, Completeness: %q, Requires: %s, ReadsFrom: %q%s, Columns: %s, Arguments: %s%s},\n",
			ident(string(r.Name)), r.Database, r.Kind, kinds(r.FurtherKinds), r.Owner, r.ExecutionCapability, r.Evidence.Kind, strs(r.Evidence.Identity), strs(r.Evidence.Content),
			strs(r.Untrusted), r.Persistable, r.Completeness, requires(r.Requires), r.ReadsFrom, pattern, strs(r.Columns), strs(r.Arguments), watchSuffix)
	}
	b.WriteString("}\n")
	for _, r := range relations {
		id := ident(string(r.Name))
		fmt.Fprintf(&b, "\n// %sRow is one row of %s.\ntype %sRow struct {\n", id, r.Name, id)
		var values []string
		hasUntrustedCol := false
		for _, c := range tables[r.Name].Columns {
			if c.Hidden {
				continue
			}
			if c.Name == "untrusted" {
				hasUntrustedCol = true
			}
			goType, wrap := "string", "text"
			if c.Type == "INTEGER" {
				goType, wrap = "int64", "integer"
			}
			field := ident(c.Name)
			if c.Required {
				fmt.Fprintf(&b, "\t%s %s\n", field, goType)
				values = append(values, "r."+field)
			} else {
				fmt.Fprintf(&b, "\t%s *%s\n", field, goType)
				values = append(values, wrap+"(r."+field+")")
			}
		}
		if len(r.Untrusted) > 0 && !hasUntrustedCol {
			b.WriteString("\t// RowUntrusted marks whether this row carries untrusted content.\n")
			b.WriteString("\tRowUntrusted bool\n")
		}
		fmt.Fprintf(&b, "}\n\nfunc (r %sRow) values() []any { return []any{%s} }\n", id, strings.Join(values, ", "))
		switch {
		case hasUntrustedCol:
			fmt.Fprintf(&b, "func (r %sRow) isUntrusted() bool { return r.Untrusted != 0 }\n", id)
		case len(r.Untrusted) > 0:
			fmt.Fprintf(&b, "func (r %sRow) isUntrusted() bool { return r.RowUntrusted }\n", id)
		default:
			fmt.Fprintf(&b, "func (r %sRow) isUntrusted() bool { return false }\n", id)
		}
	}
	b.WriteString("\n// Readers binds one reader per relation. A reader is called once per\n// statement and returns the rows this actor may see alongside any typed\n// incompleteness gaps.\ntype Readers struct {\n")
	for _, r := range relations {
		id := ident(string(r.Name))
		fmt.Fprintf(&b, "\t%s func(context.Context, Request) ([]%sRow, []Incomplete, error)\n", id, id)
		if r.ReadsFrom != "" {
			fmt.Fprintf(&b, "\t%sBounds func(context.Context) (Bounds, error)\n", id)
		}
	}
	b.WriteString("}\n\nfunc (r *Readers) reader(name Name) reader {\n\tswitch name {\n")
	for _, r := range relations {
		id := ident(string(r.Name))
		fmt.Fprintf(&b, "\tcase %s:\n\t\treturn adapt(%s, r.%s)\n", id, id, id)
	}
	b.WriteString("\t}\n\treturn nil\n}\n\n// Bounds reads how far a relation reaches that is read from a number on.\nfunc (r *Readers) Bounds(ctx context.Context, name Name) (Bounds, error) {\n\tif r != nil {\n\t\tswitch name {\n")
	for _, r := range relations {
		if r.ReadsFrom != "" {
			id := ident(string(r.Name))
			fmt.Fprintf(&b, "\t\tcase %s:\n\t\t\tif r.%sBounds != nil {\n\t\t\t\treturn r.%sBounds(ctx)\n\t\t\t}\n", id, id, id)
		}
	}
	b.WriteString("\t\tdefault:\n\t\t}\n\t}\n\treturn Bounds{}, ErrNoReader\n}\n")
	return format.Source(b.Bytes())
}

func ident(snake string) string {
	var b strings.Builder
	for _, part := range strings.Split(snake, "_") {
		if part == "" {
			continue
		}
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

func strs(list []string) string {
	if len(list) == 0 {
		return "nil"
	}
	q := make([]string, len(list))
	for i, s := range list {
		q[i] = fmt.Sprintf("%q", s)
	}
	return "[]string{" + strings.Join(q, ", ") + "}"
}

func requires(list []recordrelations.Require) string {
	if len(list) == 0 {
		return "nil"
	}
	parts := make([]string, len(list))
	for i, q := range list {
		parts[i] = fmt.Sprintf("{Column: %q, From: Source{Relation: %q, Column: %q, Order: %q}}", q.Column, q.From.Relation, q.From.Column, q.From.Order)
	}
	return "[]Require{" + strings.Join(parts, ", ") + "}"
}

func renderWatch(w *recordrelations.Watch) string {
	if w == nil {
		return "nil"
	}
	var fields []string
	if w.Kind != "" {
		fields = append(fields, fmt.Sprintf("Kind: %q", w.Kind))
	}
	if w.UnwatchableReason != "" {
		fields = append(fields, fmt.Sprintf("UnwatchableReason: %q", w.UnwatchableReason))
	}
	if len(w.RevisionInputs) > 0 {
		parts := make([]string, len(w.RevisionInputs))
		for i, inp := range w.RevisionInputs {
			parts[i] = fmt.Sprintf("{Store: %q, Table: %q, Contract: %q, ClockColumn: %q, ClockKind: %q, StoredInstant: %q, Generated: %t}",
				inp.Store, inp.Table, inp.Contract, inp.ClockColumn, inp.ClockKind, inp.StoredInstant, inp.Generated)
		}
		fields = append(fields, "RevisionInputs: []WatchRevisionInput{"+strings.Join(parts, ", ")+"}")
	}
	if w.Coalesce != "" {
		fields = append(fields, fmt.Sprintf("Coalesce: %q", w.Coalesce))
	}
	if w.SubscriptionScoped {
		fields = append(fields, "SubscriptionScoped: true")
	}
	if w.RevisionScope != "" {
		fields = append(fields, fmt.Sprintf("RevisionScope: %q", w.RevisionScope))
	}
	if w.OccurrenceKey != "" {
		fields = append(fields, fmt.Sprintf("OccurrenceKey: %q", w.OccurrenceKey))
	}
	if w.Epoch != "" {
		fields = append(fields, fmt.Sprintf("Epoch: %q", w.Epoch))
	}
	if w.Retention != 0 {
		fields = append(fields, fmt.Sprintf("Retention: %d", w.Retention))
	}
	if w.SinceOpen != nil {
		fields = append(fields, fmt.Sprintf("SinceOpen: &WatchSinceOpen{EventValue: %q, StateRelation: %q, StateKey: %q}",
			w.SinceOpen.EventValue, w.SinceOpen.StateRelation, w.SinceOpen.StateKey))
	}
	if len(w.Keys) > 0 {
		parts := make([]string, len(w.Keys))
		for i, k := range w.Keys {
			parts[i] = fmt.Sprintf("{Columns: %s, Stability: %q, Disclosure: %q}", strs(k.Columns), k.Stability, k.Disclosure)
		}
		fields = append(fields, "Keys: []WatchKey{"+strings.Join(parts, ", ")+"}")
	}
	if len(w.SnapshotScoped) > 0 {
		fields = append(fields, "SnapshotScoped: "+strs(w.SnapshotScoped))
	}
	if len(w.Kinds) > 0 {
		parts := make([]string, len(w.Kinds))
		for i, ke := range w.Kinds {
			inps := "nil"
			if len(ke.RevisionInputs) > 0 {
				ip := make([]string, len(ke.RevisionInputs))
				for j, inp := range ke.RevisionInputs {
					ip[j] = fmt.Sprintf("{Store: %q, Table: %q, Contract: %q, ClockColumn: %q, ClockKind: %q, StoredInstant: %q, Generated: %t}",
						inp.Store, inp.Table, inp.Contract, inp.ClockColumn, inp.ClockKind, inp.StoredInstant, inp.Generated)
				}
				inps = "[]WatchRevisionInput{" + strings.Join(ip, ", ") + "}"
			}
			parts[i] = fmt.Sprintf("{Kind: %q, Roles: %s, RevisionInputs: %s, PermissionKind: %q, InapplicableColumns: %s}",
				ke.Kind, strs(ke.Roles), inps, ke.PermissionKind, strs(ke.InapplicableColumns))
		}
		fields = append(fields, "Kinds: []WatchKindEntry{"+strings.Join(parts, ", ")+"}")
	}
	return "&Watch{" + strings.Join(fields, ", ") + "}"
}
