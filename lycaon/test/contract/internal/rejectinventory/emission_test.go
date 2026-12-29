package rejectinventory

import (
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestMultiAssignCarrierCodeIsEmitted(t *testing.T) {
	const src = `package sample

type Carrier struct {
	Code         string
	FailureClass string
}

func emitMulti() Carrier {
	var r Carrier
	r.Code, r.FailureClass = "TEST_MULTI_ASSIGN_CODE", "policy_rejection"
	return r
}
`
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sample.go", src, 0)
	if err != nil {
		t.Fatalf("parse sample: %v", err)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: importer.Default()}
	tpkg, err := conf.Check("example.com/sample", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatalf("typecheck sample: %v", err)
	}
	pkg := &packages.Package{
		PkgPath:   tpkg.Path(),
		Name:      tpkg.Name(),
		Fset:      fset,
		Syntax:    []*ast.File{file},
		Types:     tpkg,
		TypesInfo: info,
	}
	s := &scan{
		carriers:   map[string]bool{"example.com/sample.Carrier": true},
		forwarders: map[string]forwarder{},
	}
	var found []emission
	ast.Inspect(file, func(n ast.Node) bool {
		if _, ok := n.(*ast.AssignStmt); !ok {
			return true
		}
		found = append(found, s.emissionsOf(pkg, n)...)
		return true
	})
	if len(found) != 1 {
		t.Fatalf("emissions on multi-assign = %d (%+v), want 1", len(found), found)
	}
	if found[0].kind != KindCarrierAssign {
		t.Fatalf("kind = %q, want %q", found[0].kind, KindCarrierAssign)
	}
	if got := types.ExprString(found[0].code); got != `"TEST_MULTI_ASSIGN_CODE"` {
		t.Fatalf("code expr = %s, want %q", got, `"TEST_MULTI_ASSIGN_CODE"`)
	}
	if !found[0].authority {
		t.Fatalf("authority = false for sibling FailureClass = policy_rejection, want true")
	}
}
