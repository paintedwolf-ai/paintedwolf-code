package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/denvocabtest"
)

// Resolve policy families through the stock catalog just as the generator does.
// The bundled document must carry the complete ordered projection.
func TestBundleCoversAllWireDeclarations(t *testing.T) {
	t.Parallel()
	docs := filepath.Join("..", "..", "..", "docs")
	decls, err := loadVocabDir(filepath.Join(docs, "openapi", "vocab"))
	testutil.FailErr(t, "load vocabulary declarations", err)
	raw, err := os.ReadFile(filepath.Join(docs, "openapi.yaml"))
	testutil.FailErr(t, "read OpenAPI bundle", err)
	schemas := denvocabtest.StringEnums(t, raw)
	selected := 0
	for _, decl := range decls {
		if !decl.projectsToOpenAPI() {
			continue
		}
		selected++
		want := make([]string, len(decl.Values))
		for i, member := range decl.Values {
			want[i] = member.ID
		}
		schema := schemas[decl.Name]
		if !slices.Equal(schema, want) {
			t.Errorf("wire declaration %s projects %v, bundle has %v", decl.Name, want, schema)
		}
	}
	if selected == 0 {
		t.Fatal("no wire projections selected")
	}
}
