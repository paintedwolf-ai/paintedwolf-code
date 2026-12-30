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
	"sort"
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
	body, err := render(relations, tables, catalog.OutcomeNoticesUnknown)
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

func render(relations []recordrelations.Relation, tables map[recordrelations.Name]recordrelations.Table, outcomeNoticesUnknown string) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("// Code generated by codegen-record-relations. DO NOT EDIT.\n\n")
	b.WriteString("package recordrelations\n\nimport \"context\"\n\n")
	b.WriteString("// Relation names, one per catalog entry.\nconst (\n")
	for _, r := range relations {
		fmt.Fprintf(&b, "\t%s Name = %q\n", ident(string(r.Name)), r.Name)
	}
	b.WriteString(")\n\n// OutcomeNoticesUnknown is the caller-facing notice from tools/record-relations.yaml\n// when committed row outcomes cannot be read after a write.\n")
	fmt.Fprintf(&b, "const OutcomeNoticesUnknown = %q\n\n", outcomeNoticesUnknown)
	b.WriteString("var compiled = []Relation{\n")
	for _, r := range relations {
		reads := ""
		if r.ReadColumns.Declared() {
			reads = fmt.Sprintf(" ReadColumns: ReadColumns{Identity: %s, Content: %s},", strs(r.ReadColumns.Identity), strs(r.ReadColumns.Content))
		}
		fmt.Fprintf(&b, "\t{Name: %s, Database: %q, Kind: %q, FurtherKinds: %s, Owner: %q, ExecutionCapability: %q, Evidence: Evidence{Kind: %q, Identity: %s, Content: %s},%s Untrusted: %s, Persistable: %t, Completeness: %q, Requires: %s, Columns: %s, Arguments: %s, Write: %s},\n",
			ident(string(r.Name)), r.Database, r.Kind, kinds(r.FurtherKinds), r.Owner, r.ExecutionCapability, r.Evidence.Kind, strs(r.Evidence.Identity), strs(r.Evidence.Content), reads,
			strs(r.Untrusted), r.Persistable, r.Completeness, requires(r.Requires), strs(r.Columns), strs(r.Arguments), writeSpec(r.Write))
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
	}
	b.WriteString("}\n\nfunc (r *Readers) reader(name Name) reader {\n\tswitch name {\n")
	for _, r := range relations {
		id := ident(string(r.Name))
		fmt.Fprintf(&b, "\tcase %s:\n\t\treturn adapt(%s, r.%s)\n", id, id, id)
	}
	b.WriteString("\t}\n\treturn nil\n}\n")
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

func writeSpec(w *recordrelations.WriteSpec) string {
	if w == nil {
		return "nil"
	}
	colNames := make([]string, 0, len(w.Columns))
	for col := range w.Columns {
		colNames = append(colNames, col)
	}
	sort.Strings(colNames)
	cols := make([]string, len(colNames))
	for i, col := range colNames {
		spec := w.Columns[col]
		ref := ""
		if r := spec.References; r != nil {
			ref = fmt.Sprintf(", References: &ColumnReference{Relation: %q, Column: %q}", r.Relation, r.Column)
		}
		cols[i] = fmt.Sprintf("%q: {Authority: %q, Shape: %q%s}", col, spec.Authority, spec.Shape, ref)
	}
	ops := make([]string, len(w.Operations))
	for i, op := range w.Operations {
		owners := make([]string, len(op.Owner))
		for j, o := range op.Owner {
			owners[j] = fmt.Sprintf("{Role: %q, RequiredColumns: %s, HostColumns: %s, ForbiddenColumns: %s}",
				o.Role, strs(o.RequiredColumns), strs(o.HostColumns), strs(o.ForbiddenColumns))
		}
		forms := make([]string, len(op.Forms))
		for j, f := range op.Forms {
			forms[j] = fmt.Sprintf("{Kind: %q, Columns: %s}", f.Kind, strs(f.Columns))
		}
		disc := "nil"
		if op.Discriminator != nil {
			disc = fmt.Sprintf("&WriteDiscriminator{Column: %q, Values: %s}", op.Discriminator.Column, strs(op.Discriminator.Values))
		}
		defaults := "nil"
		if len(op.Defaults) > 0 {
			defKeys := make([]string, 0, len(op.Defaults))
			for k := range op.Defaults {
				defKeys = append(defKeys, k)
			}
			sort.Strings(defKeys)
			defParts := make([]string, len(defKeys))
			for j, k := range defKeys {
				defParts[j] = fmt.Sprintf("%q: %T(%#v)", k, op.Defaults[k], op.Defaults[k])
			}
			defaults = "map[string]any{" + strings.Join(defParts, ", ") + "}"
		}
		ops[i] = fmt.Sprintf("{ID: %q, Owner: []WriteOwnerRule{%s}, Forms: []WriteFormSpec{%s}, Discriminator: %s, Settles: %q, Service: %q, Effect: %q, Ask: %q, StableKey: %s, IDColumn: %q, Defaults: %s, HostDefaults: %s, PermanentRows: %t, ImmutableRows: %t, ReadBackStagedOnly: %t, OpensNewRound: %t, ReleasedTools: %s}",
			op.ID, strings.Join(owners, ", "), strings.Join(forms, ", "), disc, op.Settles, op.Service, op.Effect, op.Ask,
			strs(op.StableKey), op.IDColumn, defaults, strs(op.HostDefaults), op.PermanentRows, op.ImmutableRows, op.ReadBackStagedOnly, op.OpensNewRound, strs(op.ReleasedTools))
	}
	notices := "nil"
	if len(w.OutcomeNotices) > 0 {
		noticeKeys := make([]string, 0, len(w.OutcomeNotices))
		for k := range w.OutcomeNotices {
			noticeKeys = append(noticeKeys, k)
		}
		sort.Strings(noticeKeys)
		noticeParts := make([]string, len(noticeKeys))
		for i, k := range noticeKeys {
			noticeParts[i] = fmt.Sprintf("%q: %q", k, w.OutcomeNotices[k])
		}
		notices = "map[string]string{" + strings.Join(noticeParts, ", ") + "}"
	}
	return fmt.Sprintf("&WriteSpec{Columns: map[string]WriteColumnSpec{%s}, OwnRows: %t, JobColumn: %q, OutcomeNotices: %s, Operations: []WriteOperation{%s}}",
		strings.Join(cols, ", "), w.OwnRows, w.JobColumn, notices, strings.Join(ops, ", "))
}
