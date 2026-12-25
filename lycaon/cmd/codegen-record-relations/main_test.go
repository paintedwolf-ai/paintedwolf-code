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
	if _, err := recordrelations.Close(catalog, tables, vocab); err != nil {
		t.Fatalf("product DDL does not close: %v", err)
	}
}
