package contract

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/webresearch"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/wirespec"
)

// TestWebSearchProviderEnumCoversCatalog checks catalog and wire parity.
func TestWebSearchProviderEnumCoversCatalog(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	cat, err := webresearch.LoadCatalog()
	contractcheck.FailErr(t, "LoadCatalog", err)
	spec, err := wirespec.ReadSpec(root)
	contractcheck.FailErr(t, "read docs/openapi.yaml", err)
	openAPI, err := spec.Enums()
	contractcheck.FailErr(t, "load OpenAPI enums", err)
	want := append(cat.IDs(), "direct")
	contractcheck.FailSetEqual(t, "WebSearchProvider OpenAPI enum vs catalog ids + direct", want, openAPI["WebSearchProvider"])
}

func TestWebResearchCatalogRegistrySubset(t *testing.T) {
	cat, err := webresearch.LoadCatalog()
	contractcheck.FailErr(t, "LoadCatalog", err)

	reg := webresearch.NewRegistry(cat, nil)
	contractcheck.FailErr(t, "RegisterCatalogProviders", webresearch.RegisterCatalogProviders(t.Context(), reg))

	for _, entry := range cat.Entries() {
		p := reg.Get(entry.ID)
		if p == nil {
			t.Fatalf("registry missing catalog provider %q", entry.ID)
		}
		if p.ID() != entry.ID {
			t.Fatalf("registered provider for %q reported ID %q", entry.ID, p.ID())
		}
		typed, ok := p.(interface {
			Kind() webresearch.ProviderKind
		})
		if !ok {
			t.Fatalf("registered provider %q (%T) does not expose Kind()", entry.ID, p)
		}
		if typed.Kind() != entry.Kind {
			t.Fatalf("registered provider %q kind = %q, want catalog kind %q", entry.ID, typed.Kind(), entry.Kind)
		}
	}
}

// Provider behaviour lives in catalog specs and credential presence, never in a
// comparison or case against a provider id.
func TestWebResearchNoProviderIDBehaviorBranches(t *testing.T) {
	t.Parallel()
	cat, err := webresearch.LoadCatalog()
	contractcheck.FailErr(t, "LoadCatalog", err)
	ids := map[string]bool{}
	for _, id := range cat.IDs() {
		ids[id] = true
	}
	if len(ids) == 0 {
		t.Fatal("catalog has no provider ids")
	}
	dir := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal", "webresearch")
	corpus, err := contractcheck.LoadGoASTCorpusMode(dir, parser.SkipObjectResolution)
	contractcheck.FailErr(t, "load webresearch corpus", err)
	files := corpus.Production()
	if len(files) == 0 {
		t.Fatal("webresearch has no production sources")
	}
	var violations []string
	report := func(expr ast.Expr) {
		lit, ok := expr.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return
		}
		if value, err := strconv.Unquote(lit.Value); err == nil && ids[value] {
			violations = append(violations, fmt.Sprintf("%s: branch on provider id %q", corpus.Fset.Position(lit.Pos()), value))
		}
	}
	for _, file := range files {
		ast.Inspect(file.AST, func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.BinaryExpr:
				if node.Op == token.EQL || node.Op == token.NEQ {
					report(node.X)
					report(node.Y)
				}
			case *ast.CaseClause:
				for _, expr := range node.List {
					report(expr)
				}
			}
			return true
		})
	}
	contractcheck.FailViolations(t, "provider-id behaviour branches in webresearch", violations)
}
