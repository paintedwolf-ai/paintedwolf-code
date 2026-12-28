package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGeneratedCatalogMatchesCommitted(t *testing.T) {
	outGo := filepath.Join(t.TempDir(), "relations.generated.go")
	if err := run([]string{"--out-go", outGo}, &bytes.Buffer{}); err != nil {
		t.Fatalf("run codegen: %v", err)
	}
	generated, err := os.ReadFile(outGo) // #nosec G304 -- test temp path
	testutil.FailErr(t, "read file", err)
	committed, err := os.ReadFile(filepath.Join("..", "..", "internal", "recordrelations", "relations.generated.go"))
	if err != nil || !bytes.Equal(generated, committed) {
		t.Fatalf("committed generation is stale: %v", err)
	}
	if err := run([]string{"--out-go", outGo, "--check"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("check: %v", err)
	}
	if err := os.WriteFile(outGo, []byte("stale"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if run([]string{"--out-go", outGo, "--check"}, &bytes.Buffer{}) == nil {
		t.Fatal("stale output passed the check")
	}
	if run(nil, &bytes.Buffer{}) == nil || run([]string{"--unknown"}, &bytes.Buffer{}) == nil {
		t.Fatal("invalid arguments were accepted")
	}
}

// A records table the catalog does not declare, or an entry the DDL lacks,
// stops generation.
func TestGenerationRequiresClosure(t *testing.T) {
	catalog, err := recordrelations.Load()
	testutil.FailErr(t, "recordrelations.Load failed", err)
	vocab, err := vocabulary()
	testutil.FailErr(t, "vocabulary failed", err)
	for name, ddl := range map[string]string{
		"undeclared table": schema.Reference() + "\nCREATE TABLE records.unlisted(x TEXT);",
		"missing table":    schema.Reference() + "\nDROP TABLE records.system_info;",
	} {
		tables, err := readTables(ddl, catalog)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := recordrelations.Close(catalog, tables, vocab); err == nil {
			t.Errorf("%s: generation closed", name)
		}
	}
	tables, err := readTables(schema.Reference(), catalog)
	testutil.FailErr(t, "readTables failed", err)
	closed, err := recordrelations.Close(catalog, tables, vocab)
	if err != nil {
		t.Fatalf("product DDL does not close: %v", err)
	}
	if _, err := render(closed, tables); err != nil {
		t.Fatalf("product DDL does not render: %v", err)
	}
}

func TestGenerationRejectsUnsupportedColumnTypesAndInvalidUntrustedMarker(t *testing.T) {
	catalog, err := recordrelations.Load()
	testutil.FailErr(t, "recordrelations.Load failed", err)
	vocab, err := vocabulary()
	testutil.FailErr(t, "vocabulary failed", err)

	// Confirm the real qualified schema has an intentional main.coverage / records.coverage overlap
	// and preserves nullable non-marker columns alongside required INTEGER untrusted markers.
	baseTables, err := readTables(schema.Reference(), catalog)
	testutil.FailErr(t, "readTables product DDL", err)
	if cov, ok := baseTables[recordrelations.Coverage]; !ok || cov.Database != recordrelations.RecordsDatabase {
		t.Fatalf("expected records.coverage in product DDL, got %+v (ok=%v)", cov, ok)
	}

	// Replace records.system_info with invalid column representations via real qualified DDL.
	cases := map[string]string{
		"visible BLOB column": schema.Reference() + `
DROP TABLE records.system_info;
CREATE TABLE records.system_info (
	key TEXT NOT NULL,
	value BLOB NOT NULL
);`,
		"visible REAL column": schema.Reference() + `
DROP TABLE records.system_info;
CREATE TABLE records.system_info (
	key TEXT NOT NULL,
	value REAL NOT NULL
);`,
		"nullable untrusted INTEGER marker": schema.Reference() + `
DROP TABLE records.messages;
CREATE TABLE records.messages (
	session_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	created_at TEXT NOT NULL,
	untrusted INTEGER
);`,
		"non-integer untrusted TEXT NOT NULL marker": schema.Reference() + `
DROP TABLE records.messages;
CREATE TABLE records.messages (
	session_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	created_at TEXT NOT NULL,
	untrusted TEXT NOT NULL
);`,
	}
	for name, ddl := range cases {
		t.Run(name, func(t *testing.T) {
			tables, err := readTables(ddl, catalog)
			if err != nil {
				t.Fatalf("readTables(%s): %v", name, err)
			}
			if _, err := recordrelations.Close(catalog, tables, vocab); err == nil {
				t.Fatalf("%s: expected Close to reject invalid DDL representation", name)
			}
		})
	}

	// Positive control: optional nullable non-marker TEXT/INTEGER columns remain valid through Close and render.
	optionalDDL := schema.Reference() + `
DROP TABLE records.system_info;
CREATE TABLE records.system_info (
	key TEXT,
	value INTEGER
);`
	optTables, err := readTables(optionalDDL, catalog)
	testutil.FailErr(t, "readTables optional non-marker columns", err)
	optClosed, err := recordrelations.Close(catalog, optTables, vocab)
	if err != nil {
		t.Fatalf("optional non-marker columns should close: %v", err)
	}
	if _, err := render(optClosed, optTables); err != nil {
		t.Fatalf("optional non-marker columns should render: %v", err)
	}
}
