//go:build integration

package gitadmin

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// handlerSources lists this package's production files, split into the Git
// read/mutation handlers and the worktree handlers.
func handlerSources(t *testing.T) (git, worktree []string) {
	t.Helper()
	paths, err := filepath.Glob("*.go")
	testutil.FailErr(t, "glob handler sources", err)
	for _, path := range paths {
		switch {
		case strings.HasSuffix(path, "_test.go"):
		case strings.HasPrefix(path, "worktree_"):
			worktree = append(worktree, path)
		default:
			git = append(git, path)
		}
	}
	if len(git) == 0 || len(worktree) == 0 {
		t.Fatalf("handler sources git=%v worktree=%v", git, worktree)
	}
	return git, worktree
}

func TestGitHandlersNoPrimaryRootPath(t *testing.T) {
	sources, _ := handlerSources(t)
	fset := token.NewFileSet()
	for _, path := range sources {
		src, err := os.ReadFile(path)
		testutil.FailErr(t, "read "+path, err)
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if ident, ok := n.(*ast.Ident); ok {
				if ident.Name == "PrimaryRootPath" {
					t.Fatalf("%s must not reference PrimaryRootPath", path)
				}
				if ident.Name == "resolveProjectIDBody" {
					t.Fatalf("%s must not keep resolveProjectIDBody", path)
				}
			}
			return true
		})
	}
}

func stringLiteralExpr(expr ast.Expr) (string, bool) {
	switch e := expr.(type) {
	case *ast.BasicLit:
		if e.Kind != token.STRING {
			return "", false
		}
		val, err := strconv.Unquote(e.Value)
		return val, err == nil
	case *ast.BinaryExpr:
		if e.Op != token.ADD {
			return "", false
		}
		left, okL := stringLiteralExpr(e.X)
		right, okR := stringLiteralExpr(e.Y)
		if !okL || !okR {
			return "", false
		}
		return left + right, true
	case *ast.ParenExpr:
		return stringLiteralExpr(e.X)
	default:
		return "", false
	}
}

func TestGitWorktreeNoForce(t *testing.T) {
	_, worktree := handlerSources(t)
	fset := token.NewFileSet()
	for _, path := range append(worktree, filepath.Join("..", "..", "git", "worktree.go")) {
		src, err := os.ReadFile(path)
		testutil.FailErr(t, "read "+path, err)
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if expr, ok := n.(ast.Expr); ok {
				if val, ok := stringLiteralExpr(expr); ok && strings.Contains(val, "--force") {
					t.Fatalf("%s contains --force literal", path)
				}
			}
			return true
		})
	}
}
