package contract

import (
	"fmt"
	"go/ast"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// walkGoFiles visits every non-test .go file under root.
func walkGoFiles(t *testing.T, root string, fn func(path string, fset *token.FileSet, file *ast.File)) {
	t.Helper()
	corpus, err := contractcheck.LoadGoASTCorpus(root)
	contractcheck.FailErr(t, "load Go corpus", err)
	for _, file := range corpus.Files() {
		if !file.IsTest {
			fn(file.Path, corpus.Fset, file.AST)
		}
	}
}

// normalizedBody creates an identifier-neutral function fingerprint.
func normalizedBody(fn *ast.FuncDecl) (string, int) {
	var b strings.Builder
	stmts := 0
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		if _, ok := n.(ast.Stmt); ok {
			stmts++
		}
		switch node := n.(type) {
		case *ast.Ident:
			b.WriteString("@")
		case *ast.BasicLit:
			b.WriteString(node.Value)
		default:
			fmt.Fprintf(&b, "%T", n)
		}
		return true
	})
	return b.String(), stmts
}

// TestNoDuplicatedPrimitiveLogic detects copied non-trivial functions.
func TestNoDuplicatedPrimitiveLogic(t *testing.T) {
	// Small shapes collide too often to identify copied logic.
	const minStmts = 10
	// Tool packages form one comparison domain.
	root := filepath.Join(contractcheck.RepoRoot(t), "lycaon", "internal", "tools")
	type site struct{ pkg, name, pos string }
	bodies := map[string][]site{}

	walkGoFiles(t, root, func(path string, fset *token.FileSet, file *ast.File) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key, stmts := normalizedBody(fn)
			if stmts < minStmts || countLiteralDigits(key) < 2 {
				continue
			}
			bodies[key] = append(bodies[key], site{
				pkg: file.Name.Name, name: fn.Name.Name, pos: fset.Position(fn.Pos()).String(),
			})
		}
	})

	var dupes []string
	for _, sites := range bodies {
		pkgs := map[string]bool{}
		for _, s := range sites {
			pkgs[s.pkg] = true
		}
		if len(pkgs) < 2 {
			continue
		}
		var where []string
		for _, s := range sites {
			where = append(where, s.pkg+"."+s.name+" ("+s.pos+")")
		}
		sort.Strings(where)
		dupes = append(dupes, strings.Join(where, " == "))
	}
	if len(dupes) > 0 {
		sort.Strings(dupes)
		t.Fatalf("identical logic duplicated across packages — extract one definition so copies cannot drift:\n  %s",
			strings.Join(dupes, "\n  "))
	}
}

// countLiteralDigits measures whether a fingerprint has distinctive constants.
func countLiteralDigits(key string) int {
	n := 0
	for _, r := range key {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n
}
