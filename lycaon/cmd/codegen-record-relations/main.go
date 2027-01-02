// Command codegen-record-relations joins the platform relation catalog
// (tools/record-relations.yaml) with the product DDL and emits the compiled
// catalog, one typed row per relation and one reader slot per relation.
package main

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"flag"
	"fmt"
	"go/format"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	vocabDir := flags.String("vocab", filepath.Join("..", "docs", "openapi", "vocab"), "directory of the wire vocabularies")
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
	types, err := columnTypes(*vocabDir)
	if err != nil {
		return err
	}
	queryTables, err := schema.QueryTables()
	if err != nil {
		return err
	}
	body, err := render(relations, tables, types, queryTables, catalog)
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
	v := recordrelations.Vocabulary{Owners: map[string]bool{}, Tools: map[string]bool{}, EvidenceKinds: map[string]bool{}}
	for _, owner := range tools.RowOwners {
		v.Owners[owner] = true
	}
	for tool, owner := range tools.Owner {
		v.Owners[owner] = true
		v.Tools[tool] = true
	}
	for _, owner := range tools.RecordOwners {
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

type columnType struct {
	importPath string
	goType     string
	allowed    []string
}

// cyclePackages lists vocabulary packages that are internal/recordrelations or
// transitively import it and therefore cannot be imported by it.
// capabilitygrants -> hitl -> eventoutbox -> events -> actioncard -> toolreach -> recordrelations.
// progress -> coordinator/surfacecatalog -> sandbox -> extpacks -> capabilitygrants.
// workflow and workflow/runstate -> conditions -> recordrelations.
var cyclePackages = map[string]bool{
	"lycaon/internal/capabilitygrants":  true,
	"lycaon/internal/progress":          true,
	"lycaon/internal/recordrelations":   true,
	"lycaon/internal/scan/requests":     true,
	"lycaon/internal/workflow":          true,
	"lycaon/internal/workflow/runstate": true,
}

// columnTypes gives every column whose CHECK lists a vocabulary its allowed
// values and, where a typed Go package can be imported without a cycle, that
// vocabulary's Go type.
func columnTypes(vocabDir string) (map[string]map[string]columnType, error) {
	out := map[string]map[string]columnType{}
	for relation, columns := range schema.Vocabularies() {
		out[relation] = map[string]columnType{}
		for column, name := range columns {
			raw, err := os.ReadFile(filepath.Join(vocabDir, name+".yaml")) // #nosec G304 -- repository vocabulary
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", relation, column, err)
			}
			var def struct {
				Package string `yaml:"go_package"`
				Untyped bool   `yaml:"go_untyped"`
				Type    string `yaml:"go_type"`
				Values  []struct {
					ID string `yaml:"id"`
				} `yaml:"values"`
			}
			if err := yaml.Unmarshal(raw, &def); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			allowed := make([]string, 0, len(def.Values))
			for _, v := range def.Values {
				allowed = append(allowed, v.ID)
			}
			if def.Untyped || cyclePackages[def.Package] {
				out[relation][column] = columnType{allowed: allowed}
				continue
			}
			importPath, pkgName := "github.com/lycaon/lycaon/pkg/api", "api"
			if def.Package != "" {
				importPath = "github.com/lycaon/" + def.Package
				pkgName = path.Base(def.Package)
			}
			out[relation][column] = columnType{
				importPath: importPath,
				goType:     pkgName + "." + cmp.Or(def.Type, name),
				allowed:    allowed,
			}
		}
	}
	return out, nil
}

func kinds(values []recordrelations.Kind) string {
	names := make([]string, len(values))
	for i, k := range values {
		names[i] = string(k)
	}
	return strings.Replace(strs(names), "[]string", "[]Kind", 1)
}

func render(relations []recordrelations.Relation, tables map[recordrelations.Name]recordrelations.Table, types map[string]map[string]columnType, queryTables []recordrelations.QueryTable, catalog recordrelations.Catalog) ([]byte, error) {
	importSet := map[string]bool{}
	hasRowValidation := false
	for _, r := range relations {
		for _, c := range tables[r.Name].Columns {
			if c.Hidden {
				continue
			}
			if ct := types[string(r.Name)][c.Name]; ct.importPath != "" {
				importSet[ct.importPath] = true
			}
			if len(types[string(r.Name)][c.Name].allowed) > 0 {
				hasRowValidation = true
			}
		}
	}
	imports := make([]string, 0, len(importSet))
	for p := range importSet {
		imports = append(imports, p)
	}
	slices.Sort(imports)

	var b bytes.Buffer
	b.WriteString("// Code generated by codegen-record-relations. DO NOT EDIT.\n\n")
	b.WriteString("package recordrelations\n\nimport (\n\t\"context\"\n")
	if hasRowValidation {
		b.WriteString("\t\"fmt\"\n\t\"slices\"\n")
	}
	if len(imports) > 0 {
		b.WriteByte('\n')
		for _, p := range imports {
			fmt.Fprintf(&b, "\t%q\n", p)
		}
	}
	b.WriteString(")\n\n")
	b.WriteString("// Relation names, one per catalog entry.\nconst (\n")
	for _, r := range relations {
		fmt.Fprintf(&b, "\t%s Name = %q\n", ident(string(r.Name)), r.Name)
	}
	b.WriteString(")\n\nvar queryTables = []QueryTable{\n")
	for _, t := range queryTables {
		fmt.Fprintf(&b, "\t{Name: %q, Database: %q},\n", t.Name, t.Database)
	}
	b.WriteString("}\n\n// OutcomeNoticesUnknown is told when the outcomes of written records cannot be read.\n")
	fmt.Fprintf(&b, "const OutcomeNoticesUnknown = %q\n\n", catalog.OutcomeNoticesUnknown)
	fmt.Fprintf(&b, "// RowCounts is what a result says of the rows that a call wrote.\nvar RowCounts = RowCountText{Changed: %q, Same: %q}\n\n", catalog.RowCounts.Changed, catalog.RowCounts.Same)
	fmt.Fprintf(&b, "// UnmatchedRows is what a result says of a statement that wrote no row.\nvar UnmatchedRows = UnmatchedText{Change: %q, Add: %q, Rows: %q}\n\n", catalog.Unmatched.Change, catalog.Unmatched.Add, catalog.Unmatched.Rows)
	fmt.Fprintf(&b, "// ResultWorker is what a result says of the worker that a row started or whose result it took.\nvar ResultWorker = ResultWorkerText{Stopped: %q, Unread: %q, Scratch: %q}\n\n", catalog.ResultWorker.Stopped, catalog.ResultWorker.Unread, catalog.ResultWorker.Scratch)
	fmt.Fprintf(&b, "func init() {\n\tAfterCommand = AfterCommandText{Outcome: %q, ReadBeforeLanding: %q}\n}\n\n", catalog.AfterCommand.Outcome, catalog.AfterCommand.ReadBeforeLanding)
	b.WriteString("var databaseLabels = map[Database]DatabaseLabels{\n")
	for _, database := range slices.Sorted(maps.Keys(catalog.DatabaseLabels)) {
		labels := catalog.DatabaseLabels[database]
		fmt.Fprintf(&b, "\t%q: {Use: %s, Read: %s, Change: %s},\n", database, stepLabel(labels.Use), stepLabel(labels.Read), stepLabel(labels.Change))
	}
	b.WriteString("}\n\n")
	b.WriteString("func init() {\n\tretiredNoEffect = map[string]bool{\n")
	retiredNoEffect := slices.Clone(catalog.RetiredNoEffect)
	slices.Sort(retiredNoEffect)
	for _, tool := range retiredNoEffect {
		if tool = strings.TrimSpace(tool); tool != "" {
			fmt.Fprintf(&b, "\t\t%q: true,\n", tool)
		}
	}
	b.WriteString("\t}\n}\n\n")
	b.WriteString("var compiled = []Relation{\n")
	for _, r := range relations {
		reads, pattern, watchSuffix := "", "", ""
		if r.ReadColumns.Declared() {
			reads = fmt.Sprintf(" ReadColumns: ReadColumns{Identity: %s, Content: %s},", strs(r.ReadColumns.Identity), strs(r.ReadColumns.Content))
		}
		if len(r.FileText) > 0 {
			reads += fmt.Sprintf(" FileText: %s,", strs(r.FileText))
		}
		if end := r.ShowsEnd; end.Declared() {
			reads += fmt.Sprintf(" ShowsEnd: ShowsEnd{Work: %q, ID: %q, By: %s},", end.Work, end.ID, strs(end.By))
		}
		if r.Pattern != "" {
			pattern = fmt.Sprintf(", Pattern: %q", r.Pattern)
		}
		if len(r.ReleasedReads) > 0 {
			pattern += ", ReleasedReads: " + releasedReads(r.ReleasedReads)
		}
		if r.Watch != nil {
			watchSuffix = ", Watch: " + renderWatch(r.Watch)
		}
		fmt.Fprintf(&b, "\t{Name: %s, Database: %q, Kind: %q, FurtherKinds: %s, Owner: %q, ExecutionCapability: %q, RequiresTool: %q, WorkerRows: %q, Evidence: Evidence{Kind: %q, Identity: %s, Content: %s},%s Untrusted: %s, Persistable: %t, Completeness: %q, Subject: %q, Requires: %s, Disambiguates: %s, ReadsFrom: %q%s, Label: %q,%s Columns: %s, Arguments: %s, Write: %s%s},\n",
			ident(string(r.Name)), r.Database, r.Kind, kinds(r.FurtherKinds), r.Owner, r.ExecutionCapability, r.RequiresTool, r.WorkerRows, r.Evidence.Kind, strs(r.Evidence.Identity), strs(r.Evidence.Content), reads,
			strs(r.Untrusted), r.Persistable, r.Completeness, r.Subject, requires(r.Requires), requires(r.Disambiguates), r.ReadsFrom, pattern, r.Label, presentation(r.Presentation), strs(r.Columns), strs(r.Arguments), writeSpec(r.Write), watchSuffix)
	}
	b.WriteString("}\n")
	for _, r := range relations {
		id := ident(string(r.Name))
		fmt.Fprintf(&b, "\n// %sRow is one row of %s.\ntype %sRow struct {\n", id, r.Name, id)
		var values []string
		type colCheck struct {
			field    string
			col      string
			required bool
			typed    bool
			allowed  []string
		}
		var checks []colCheck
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
			closed := types[string(r.Name)][c.Name]
			if len(closed.allowed) > 0 {
				checks = append(checks, colCheck{
					field:    field,
					col:      c.Name,
					required: c.Required,
					typed:    closed.goType != "",
					allowed:  closed.allowed,
				})
			}
			if closed.goType != "" {
				if c.Required {
					fmt.Fprintf(&b, "\t%s %s\n", field, closed.goType)
					values = append(values, "string(r."+field+")")
				} else {
					fmt.Fprintf(&b, "\t%s *%s\n", field, closed.goType)
					values = append(values, "text(r."+field+")")
				}
				continue
			}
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
		if len(checks) > 0 {
			fmt.Fprintf(&b, "func (r %sRow) validate() error {\n", id)
			for _, chk := range checks {
				if chk.required {
					val := "r." + chk.field
					if chk.typed {
						val = "string(" + val + ")"
					}
					fmt.Fprintf(&b, "\tif !slices.Contains(%s, %s) {\n\t\treturn fmt.Errorf(\"record relation %s.%s: unlisted value %%q\", %s)\n\t}\n",
						strs(chk.allowed), val, r.Name, chk.col, val)
				} else {
					val := "*r." + chk.field
					if chk.typed {
						val = "string(" + val + ")"
					}
					fmt.Fprintf(&b, "\tif r.%s != nil && !slices.Contains(%s, %s) {\n\t\treturn fmt.Errorf(\"record relation %s.%s: unlisted value %%q\", %s)\n\t}\n",
						chk.field, strs(chk.allowed), val, r.Name, chk.col, val)
				}
			}
			b.WriteString("\treturn nil\n}\n")
		}
	}
	b.WriteString("\n// Readers binds one reader per relation. A reader is called once per\n// statement and returns the rows this actor may see alongside any typed\n// incompleteness gaps.\ntype Readers struct {\n\t// FileTextShown records text of files before rows with it are returned.\n\tFileTextShown FileTextShown\n")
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

func releasedCalls(calls map[string]recordrelations.ReleasedCall) string {
	if len(calls) == 0 {
		return "nil"
	}
	parts := make([]string, 0, len(calls))
	for _, tool := range slices.Sorted(maps.Keys(calls)) {
		c := calls[tool]
		parts = append(parts, fmt.Sprintf("%q: {Each: %q, OrEach: %q, Clear: %q, Prefix: %q, Set: %#v, Columns: %#v, Where: %#v, Expressions: %#v}", tool, c.Each, c.OrEach, c.Clear, c.Prefix, c.Set, c.Columns, c.Where, c.Expressions))
	}
	return "map[string]ReleasedCall{" + strings.Join(parts, ", ") + "}"
}

func releasedReads(reads map[string][]recordrelations.ReleasedRead) string {
	parts := make([]string, 0, len(reads))
	for _, tool := range slices.Sorted(maps.Keys(reads)) {
		entries := make([]string, len(reads[tool]))
		for i, r := range reads[tool] {
			where := make([]string, len(r.Where))
			for j, c := range r.Where {
				is, from := "nil", "nil"
				if c.Is != nil {
					is = fmt.Sprintf("%#v", c.Is)
				}
				if c.From != nil {
					from = fmt.Sprintf("&ReadLookup{Relation: %q, Column: %q, Key: %q, Argument: %q}", c.From.Relation, c.From.Column, c.From.Key, c.From.Argument)
				}
				where[j] = fmt.Sprintf("{Column: %q, Argument: %q, Is: %s, Compare: %q, File: %t, Optional: %t, Default: %q, From: %s}", c.Column, c.Argument, is, c.Compare, c.File, c.Optional, c.Default, from)
			}
			entries[i] = fmt.Sprintf("{Only: %#v, Select: %s, Distinct: %t, Where: []ReadCondition{%s}, Newest: %q, Oldest: %q, Limit: %q, Opens: %t}", r.Only, strs(r.Select), r.Distinct, strings.Join(where, ", "), r.Newest, r.Oldest, r.Limit, r.Opens)
		}
		parts = append(parts, fmt.Sprintf("%q: {%s}", tool, strings.Join(entries, ", ")))
	}
	return "map[string][]ReleasedRead{" + strings.Join(parts, ", ") + "}"
}

// presentation is empty for a relation whose reads state no number.
func presentation(p recordrelations.Presentation) string {
	if p == (recordrelations.Presentation{}) {
		return ""
	}
	total := "nil"
	if p.Total != nil {
		total = fmt.Sprintf("&Total{Sum: %q, Level: %q, Whole: %q}", p.Total.Sum, p.Total.Level, p.Total.Whole)
	}
	return fmt.Sprintf(" Presentation: Presentation{Noun: %q, Total: %s},", p.Noun, total)
}

func requires(list []recordrelations.Require) string {
	if len(list) == 0 {
		return "nil"
	}
	parts := make([]string, len(list))
	for i, q := range list {
		parts[i] = fmt.Sprintf("{Column: %q, From: Source{Relation: %q, Column: %q, Order: %q}, Example: %q}", q.Column, q.From.Relation, q.From.Column, q.From.Order, q.Example)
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
			parts[i] = fmt.Sprintf("{Store: %q, Table: %q, Contract: %q, ClockColumn: %q, Generated: %t}",
				inp.Store, inp.Table, inp.Contract, inp.ClockColumn, inp.Generated)
		}
		fields = append(fields, "RevisionInputs: []WatchRevisionInput{"+strings.Join(parts, ", ")+"}")
	}
	if w.Coalesce != "" {
		fields = append(fields, fmt.Sprintf("Coalesce: %q", w.Coalesce))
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
		fields = append(fields, fmt.Sprintf("SinceOpen: &WatchSinceOpen{EventValue: %q, StateRelation: %q, StateKey: %q, OpenState: %q}",
			w.SinceOpen.EventValue, w.SinceOpen.StateRelation, w.SinceOpen.StateKey, w.SinceOpen.OpenState))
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
					ip[j] = fmt.Sprintf("{Store: %q, Table: %q, Contract: %q, ClockColumn: %q, Generated: %t}",
						inp.Store, inp.Table, inp.Contract, inp.ClockColumn, inp.Generated)
				}
				inps = "[]WatchRevisionInput{" + strings.Join(ip, ", ") + "}"
			}
			parts[i] = fmt.Sprintf("{Kind: %q, RevisionInputs: %s, InapplicableColumns: %s}",
				ke.Kind, inps, strs(ke.InapplicableColumns))
		}
		fields = append(fields, "Kinds: []WatchKindEntry{"+strings.Join(parts, ", ")+"}")
	}
	return "&Watch{" + strings.Join(fields, ", ") + "}"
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
		values := ""
		if len(spec.Values) > 0 {
			values = ", Values: " + strs(spec.Values)
		}
		cols[i] = fmt.Sprintf("%q: {Authority: %q, Shape: %q%s%s}", col, spec.Authority, spec.Shape, ref, values)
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
			disc = fmt.Sprintf("&WriteDiscriminator{Column: %q, Values: %s, Omitted: %t}", op.Discriminator.Column, strs(op.Discriminator.Values), op.Discriminator.Omitted)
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
		ops[i] = fmt.Sprintf("{ID: %q, Owner: []WriteOwnerRule{%s}, Forms: []WriteFormSpec{%s}, Discriminator: %s, Settles: %q, Turn: %q, Service: %q, Effect: %q, Ask: %q, StableKey: %s, IDColumn: %q, KeyAtCommit: %t, Defaults: %s, HostDefaults: %s, PermanentRows: %t, ImmutableRows: %t, ReadBackStagedOnly: %t, OpensNewRound: %t, Alone: %t, Facts: %s, Label: %q, Several: %q, Chat: ChatItem{Step: %t, Result: %q, Message: %q}, Approval: %s, ReleasedTools: %s, ReleasedCalls: %s}",
			op.ID, strings.Join(owners, ", "), strings.Join(forms, ", "), disc, op.Settles, op.Turn, op.Service, op.Effect, op.Ask,
			strs(op.StableKey), op.IDColumn, op.KeyAtCommit, defaults, strs(op.HostDefaults), op.PermanentRows, op.ImmutableRows, op.ReadBackStagedOnly, op.OpensNewRound, op.Alone, operationFacts(op.Facts), op.Label, op.Several, op.Chat.Step, op.Chat.Result, op.Chat.Message,
			fmt.Sprintf("RowApproval{Tier: %q, Title: %q, Text: %q, IfWrong: %q, Unjudged: %q}", op.Approval.Tier, op.Approval.Title, op.Approval.Text, op.Approval.IfWrong, op.Approval.Unjudged), strs(op.ReleasedTools), releasedCalls(op.ReleasedCalls))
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
	return fmt.Sprintf("&WriteSpec{Columns: map[string]WriteColumnSpec{%s}, OwnRows: %t, JobColumn: %q, OutcomeNotices: %s, Label: %q, Operations: []WriteOperation{%s}}",
		strings.Join(cols, ", "), w.OwnRows, w.JobColumn, notices, w.Label, strings.Join(ops, ", "))
}

func stepLabel(s recordrelations.StepLabel) string {
	return fmt.Sprintf("StepLabel{Label: %q, Group: %q}", s.Label, s.Group)
}

func operationFacts(facts []recordrelations.OperationFact) string {
	quoted := make([]string, len(facts))
	for i, fact := range facts {
		quoted[i] = fmt.Sprintf("%q", fact)
	}
	return "[]OperationFact{" + strings.Join(quoted, ", ") + "}"
}
