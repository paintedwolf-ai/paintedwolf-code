package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func TestGeneratedCatalogMatchesCommitted(t *testing.T) {
	outGo := filepath.Join(t.TempDir(), "relations.generated.go")
	vocab := filepath.Join("..", "..", "..", "docs", "openapi", "vocab")
	if err := run([]string{"--out-go", outGo, "--vocab", vocab}, &bytes.Buffer{}); err != nil {
		t.Fatalf("run codegen: %v", err)
	}
	generated, err := os.ReadFile(outGo) // #nosec G304 -- test temp path
	if err != nil {
		t.Fatal(err)
	}
	committed, err := os.ReadFile(filepath.Join("..", "..", "internal", "recordrelations", "relations.generated.go"))
	if err != nil || !bytes.Equal(generated, committed) {
		t.Fatalf("committed generation is stale: %v", err)
	}
	if err := run([]string{"--out-go", outGo, "--vocab", vocab, "--check"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("check: %v", err)
	}
	if err := os.WriteFile(outGo, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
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
	if err != nil {
		t.Fatal(err)
	}
	vocab, err := vocabulary()
	if err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recordrelations.Close(catalog, tables, vocab); err != nil {
		t.Fatalf("product DDL does not close: %v", err)
	}
}
