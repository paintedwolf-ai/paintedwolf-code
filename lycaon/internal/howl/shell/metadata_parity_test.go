package shell

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

// The independent database installs the logical DDL directly. It never calls
// schema.Objects, the graph module, its provider or the metadata adapter.
func TestMetadataParity(t *testing.T) {
	ctx := t.Context()
	db, c, err := sqlconn.Open(ctx, &sqlite.Driver{}, ":memory:")
	testutil.FailErr(t, "open", err)
	defer db.Close()
	defer c.Close()
	const extras = "CREATE TABLE custom(id INTEGER PRIMARY KEY,n TEXT);CREATE INDEX custom_n ON custom(n);"
	logical := schema.Reference() + "\n" + extras + "\n"
	if _, err = c.ExecContext(ctx, logical); err != nil {
		testutil.FailErr(t, "exec context", err)
	}
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, extras)
	var checks int
	managed := func(q string) string {
		t.Helper()
		var out, diagnostic bytes.Buffer
		r, err := Run(ctx, Invocation{Args: []string{"-readonly", mainPath, q}, Broker: h, Budget: h, Stdout: &out, Stderr: &diagnostic})
		checks++
		if err != nil || r.Status != 0 || diagnostic.Len() != 0 || h.loads != 0 {
			t.Fatalf("%s: status=%d diagnostics=%q loads=%d err=%v", q, r.Status, diagnostic.String(), h.loads, err)
		}
		return out.String()
	}
	var tables, indexes, ddls []string
	var virtuals, logicalIndexes int
	// Each virtual relation declares the module that serves it.
	objects, err := schema.Objects()
	testutil.FailErr(t, "objects", err)
	virtual := map[string]string{}
	for _, o := range objects {
		if o.Kind == schema.Graph || o.Kind == schema.Record {
			virtual[o.Name] = o.PhysicalSQL()
		}
	}
	var cliQueries, cliExpected strings.Builder
	var callIndexes []string
	checkSchema := func(dbName string) {
		t.Helper()
		prefix := ""
		if dbName != "main" {
			prefix = dbName + "."
		}
		scan, err := c.QueryContext(ctx, "SELECT type,name,tbl_name,sql FROM "+dbName+".sqlite_schema ORDER BY name")
		testutil.FailErr(t, "query context", err)
		defer func() { testutil.FailErr(t, "close schema rows", scan.Close()) }()

		var master strings.Builder
		for scan.Next() {
			var kind, name, owner string
			var declaration sql.NullString
			if err := scan.Scan(&kind, &name, &owner, &declaration); err != nil {
				testutil.FailErr(t, "scan", err)
			}
			actual := declaration.String
			physical, graph := virtual[name]
			graph = graph && dbName == "main" && kind == "table"
			if kind == "index" {
				pragma := "PRAGMA " + dbName + ".index_info(" + quote(name) + ")"
				info := stockRows(t, c, pragma)
				if owner == "calls" && declaration.Valid {
					callIndexes = append(callIndexes, declaration.String+";")
				}
				if dbName == "main" && owner != "custom" {
					logicalIndexes++
					if !strings.HasPrefix(name, "sqlite_") && managed(pragma) != "" {
						t.Errorf("materialized planner index %s", name)
					}
					continue
				}
				if declaration.Valid {
					indexes = append(indexes, prefix+name)
					if got := managed(pragma); got != info {
						t.Errorf("%s got %q expected %q", pragma, got, info)
					}
				}
			} else {
				tables = append(tables, prefix+name)
				for _, verb := range []string{"table_info", "table_xinfo", "index_list"} {
					q := "PRAGMA " + dbName + "." + verb + "(" + quote(name) + ")"
					want := stockRows(t, c, q)
					if verb != "index_list" || !graph {
						cliQueries.WriteString(q + ";\n")
						cliExpected.WriteString(want)
					}
					if verb == "index_list" && graph {
						want = ""
					}
					want = virtualColumns(verb, want)
					if got := managed(q); got != want {
						t.Errorf("%s got %q expected %q", q, got, want)
					}
				}
			}
			if declaration.Valid {
				ddls = append(ddls, declaration.String+";")
			}
			if graph {
				virtuals++
				actual = physical
			}
			fmt.Fprintf(&master, "%s|%s|%s|%s\n", kind, name, owner, actual)
		}

		if err := scan.Err(); err != nil {
			testutil.FailErr(t, "drain result rows", err)
		}
		for _, table := range []string{"sqlite_master", "sqlite_schema"} {
			q := "SELECT type,name,tbl_name,sql FROM " + dbName + "." + table + " ORDER BY name"
			if got := managed(q); got != master.String() {
				t.Errorf("%s got %q want %q", q, got, master.String())
			}
		}
	}
	checkSchema("main")
	checkSchema(schema.CatalogSchema)
	for q, want := range map[string][]string{".tables": tables, ".indexes": indexes, ".schema": ddls, ".schema calls": {strings.TrimSpace(stockRows(t, c, "SELECT sql FROM sqlite_master WHERE name='calls'")) + ";"}, ".indexes custom": {"custom_n"}} {
		raw := strings.TrimSuffix(managed(q), "\n")
		var got []string
		if raw != "" {
			got = strings.Split(raw, "\n")
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("%s got %q want %q", q, got, want)
		}
	}
	// Operator qualification uses the actual stock CLI as a second oracle.
	if binary := os.Getenv("PW_QUALIFY_STOCK_SQLITE3"); binary != "" {
		cli := exec.CommandContext(ctx, binary, "-batch", "-bail", "-init", os.DevNull, ":memory:")
		cli.Stdin = strings.NewReader(logical + cliQueries.String() + ".print %tables\n.tables\n.print %schema\n.schema calls\n.print %indexes\n.indexes custom\n")
		body, err := cli.CombinedOutput()
		if err != nil {
			t.Fatalf("stock shell %v %s", err, body)
		}
		oracle, dots, sep := strings.Cut(string(body), "%tables\n")
		if !sep || oracle != cliExpected.String() {
			t.Fatal("stock PRAGMA mismatch")
		}
		before, other, ok := strings.Cut(dots, "%schema\n")
		ddl, idx, split := strings.Cut(other, "%indexes\n")
		names := strings.Fields(before)
		slices.Sort(names)
		fields := strings.Split(strings.TrimSuffix(ddl, "\n"), "\n")
		slices.Sort(fields[1:])
		slices.Sort(callIndexes)
		if !ok || !split || !slices.Equal(names, tables) || fields[0]+"\n" != managed(".schema calls") || !slices.Equal(fields[1:], callIndexes) || idx != managed(".indexes custom") {
			t.Fatalf("CLI %q", body)
		}
		version, err := exec.CommandContext(ctx, binary, "-version").Output()
		testutil.FailErr(t, "command context", err)
		t.Logf("CLI %s", version)
	}
	t.Logf("DDL SHA256=%x checks=%d tables+views=%d virtual declarations=%d physical indexes omitted=%d provider loads=%d", sha256.Sum256([]byte(schema.Reference())), checks, len(tables), virtuals, logicalIndexes, h.loads)
}

// virtualColumns is what SQLite reports for a virtual table's arguments. An
// ordinary table keeps the HIDDEN word in the declared type instead.
func virtualColumns(verb, rows string) string {
	var out strings.Builder
	for line := range strings.Lines(rows) {
		if verb == "table_info" && strings.HasSuffix(line, " HIDDEN|0||0\n") {
			continue
		}
		if shown, ok := strings.CutSuffix(line, " HIDDEN|0||0|0\n"); ok && verb == "table_xinfo" {
			line = shown + "|0||0|1\n"
		}
		out.WriteString(line)
	}
	return out.String()
}

func stockRows(t *testing.T, c *sql.Conn, q string) string {
	t.Helper()
	rows, err := c.QueryContext(t.Context(), q)
	if err != nil {
		t.Fatal(q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	testutil.FailErr(t, "columns", err)
	var buf strings.Builder
	cells := make([]sql.NullString, len(cols))
	refs := make([]any, len(cols))
	for i := range refs {
		refs[i] = &cells[i]
	}
	for rows.Next() {
		if err := rows.Scan(refs...); err != nil {
			t.Fatal(q, err)
		}
		for i, v := range cells {
			if i > 0 {
				buf.WriteByte('|')
			}
			buf.WriteString(v.String)
		}
		buf.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		testutil.FailErr(t, "drain result rows", err)
	}
	return buf.String()
}
