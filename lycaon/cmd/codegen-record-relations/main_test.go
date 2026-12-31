package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGeneratedCatalogMatchesCommitted(t *testing.T) {
	outGo := filepath.Join(t.TempDir(), "relations.generated.go")
	vocab := filepath.Join("..", "..", "..", "docs", "openapi", "vocab")
	if err := run([]string{"--out-go", outGo, "--vocab", vocab}, &bytes.Buffer{}); err != nil {
		t.Fatalf("run codegen: %v", err)
	}
	generated, err := os.ReadFile(outGo) // #nosec G304 -- test temp path
	testutil.FailErr(t, "read file", err)
	committed, err := os.ReadFile(filepath.Join("..", "..", "internal", "recordrelations", "relations.generated.go"))
	if err != nil || !bytes.Equal(generated, committed) {
		t.Fatalf("committed generation is stale: %v", err)
	}
	if err := run([]string{"--out-go", outGo, "--vocab", vocab, "--check"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("check: %v", err)
	}
	if err := os.WriteFile(outGo, []byte("stale"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	if run([]string{"--out-go", outGo, "--vocab", vocab, "--check"}, &bytes.Buffer{}) == nil {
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
	types, err := columnTypes(filepath.Join(configlayout.FindModuleRoot(), "..", "docs", "openapi", "vocab"))
	testutil.FailErr(t, "columnTypes failed", err)
	if _, err := render(closed, tables, types, nil, catalog.OutcomeNoticesUnknown); err != nil {
		t.Fatalf("product DDL does not render: %v", err)
	}
}

func TestGenerationRejectsUnsupportedColumnTypesAndInvalidUntrustedMarker(t *testing.T) {
	catalog, err := recordrelations.Load()
	testutil.FailErr(t, "recordrelations.Load failed", err)
	vocab, err := vocabulary()
	testutil.FailErr(t, "vocabulary failed", err)

	baseDDL := schema.Reference()
	// Confirm the real qualified schema has an intentional main.coverage / records.coverage overlap
	// and closes + renders cleanly before any single-attribute mutation.
	baseTables, err := readTables(baseDDL, catalog)
	testutil.FailErr(t, "readTables product DDL", err)
	if cov, ok := baseTables[recordrelations.Coverage]; !ok || cov.Database != recordrelations.RecordsDatabase {
		t.Fatalf("expected records.coverage in product DDL, got %+v (ok=%v)", cov, ok)
	}
	baseClosed, err := recordrelations.Close(catalog, baseTables, vocab)
	testutil.FailErr(t, "baseline product DDL Close", err)
	types, err := columnTypes(filepath.Join(configlayout.FindModuleRoot(), "..", "docs", "openapi", "vocab"))
	testutil.FailErr(t, "columnTypes failed", err)
	if _, err := render(baseClosed, baseTables, types, nil, catalog.OutcomeNoticesUnknown); err != nil {
		t.Fatalf("baseline product DDL render: %v", err)
	}

	replaceOnce := func(t *testing.T, ddl, old, next string) string {
		t.Helper()
		if n := strings.Count(ddl, old); n != 1 {
			t.Fatalf("expected exactly 1 occurrence of %q in product DDL, found %d", old, n)
		}
		return strings.Replace(ddl, old, next, 1)
	}

	// Positive control: relaxing requiredness on non-marker system_info columns remains valid.
	optionalDDL := replaceOnce(t, baseDDL, "os TEXT NOT NULL", "os TEXT")
	optTables, err := readTables(optionalDDL, catalog)
	testutil.FailErr(t, "readTables optional non-marker columns", err)
	optClosed, err := recordrelations.Close(catalog, optTables, vocab)
	testutil.FailErr(t, "optional non-marker columns Close", err)
	if _, err := render(optClosed, optTables, types, nil, catalog.OutcomeNoticesUnknown); err != nil {
		t.Fatalf("optional non-marker columns render: %v", err)
	}

	// Single-token negative flips off the proven-passing product DDL:
	// - records.observations carries the real untrusted INTEGER NOT NULL marker;
	// - records.system_info carries ordinary TEXT/INTEGER visible columns.
	cases := map[string]string{
		"nullable untrusted INTEGER marker":          replaceOnce(t, baseDDL, "untrusted INTEGER NOT NULL", "untrusted INTEGER"),
		"non-integer untrusted TEXT NOT NULL marker": replaceOnce(t, baseDDL, "untrusted INTEGER NOT NULL", "untrusted TEXT NOT NULL"),
		"visible BLOB column":                        replaceOnce(t, baseDDL, "os_version TEXT", "os_version BLOB"),
		"visible REAL column":                        replaceOnce(t, baseDDL, "cpu_count INTEGER", "cpu_count REAL"),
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
}
