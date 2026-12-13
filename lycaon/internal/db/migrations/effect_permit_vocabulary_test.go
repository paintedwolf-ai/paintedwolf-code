package migrations_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
)

func requireAuthorityVocabularyCoverage(t *testing.T, covered map[hitl.AuthorityDeltaKind]bool) {
	t.Helper()
	root := filepath.Join(testutil.CheckoutRoot(t), "lycaon", "internal", "hitl")
	entries, err := os.ReadDir(root)
	testutil.FailErr(t, "read authority owner source inventory", err)
	files := []*ast.File{}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(root, entry.Name()), nil, parser.SkipObjectResolution)
		testutil.FailErr(t, "read authority owner declaration file", err)
		files = append(files, file)
	}
	declared := map[hitl.AuthorityDeltaKind]bool{}
	for _, file := range files {
		for _, declaration := range file.Decls {
			group, ok := declaration.(*ast.GenDecl)
			if !ok || group.Tok != token.CONST {
				continue
			}
			var previous *ast.ValueSpec
			for _, specification := range group.Specs {
				value := specification.(*ast.ValueSpec)
				effective := value
				if len(value.Values) == 0 {
					effective = previous
				}
				previous = effective
				if effective == nil {
					continue
				}
				kind, ok := effective.Type.(*ast.Ident)
				if !ok || kind.Name != "AuthorityDeltaKind" {
					continue
				}
				for index, name := range value.Names {
					literal, ok := effective.Values[index].(*ast.BasicLit)
					if !ok || literal.Kind != token.STRING {
						t.Fatalf("authority declaration %s needs vocabulary review", name.Name)
					}
					decoded, err := strconv.Unquote(literal.Value)
					testutil.FailErr(t, "read declared authority kind", err)
					declared[hitl.AuthorityDeltaKind(decoded)] = true
				}
			}
		}
	}
	if len(declared) == 0 {
		t.Fatal("authority owner vocabulary was not found")
	}
	catalog := map[hitl.AuthorityDeltaKind]bool{}
	for _, kind := range hitl.AuthorityDeltaKinds() {
		catalog[kind] = true
		if !declared[kind] {
			t.Errorf("hitl.AuthorityDeltaKinds() contains undeclared authority %q", kind)
		}
	}
	for kind := range declared {
		if !catalog[kind] {
			t.Errorf("declared authority %q is missing from hitl.AuthorityDeltaKinds()", kind)
		}
		if !covered[kind] {
			t.Errorf("declared authority %q has no validated migration fixture", kind)
		}
	}
	for kind := range covered {
		if !declared[kind] {
			t.Errorf("migration fixture uses undeclared authority %q", kind)
		}
	}
	// Verify chat_grants CHECK constraint in schema.sql only names kinds in hitl.AuthorityDeltaKinds().
	schemaBytes, err := os.ReadFile(filepath.Join(testutil.CheckoutRoot(t), "lycaon", "internal", "db", "schema.sql"))
	testutil.FailErr(t, "read schema.sql", err)
	schemaText := string(schemaBytes)
	const marker = "json_extract(delta_json, '$.kind') IN ("
	idx := strings.Index(schemaText, marker)
	if idx < 0 {
		t.Fatal("schema.sql missing chat_grants kind CHECK constraint")
	}
	rest := schemaText[idx+len(marker):]
	end := strings.Index(rest, ")")
	if end < 0 {
		t.Fatal("schema.sql malformed chat_grants kind CHECK constraint")
	}
	for _, part := range strings.Split(rest[:end], ",") {
		raw := strings.Trim(strings.TrimSpace(part), "'")
		if raw == "" {
			continue
		}
		if !catalog[hitl.AuthorityDeltaKind(raw)] {
			t.Errorf("schema.sql chat_grants CHECK allows kind %q outside hitl.AuthorityDeltaKinds()", raw)
		}
	}
}
