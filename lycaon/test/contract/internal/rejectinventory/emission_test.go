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

func TestMultiReturnCallAssignResolvesCodeAtLHSResultIndex(t *testing.T) {
	const src = `package sample

type Carrier struct {
	Code string
}

func pair() (string, string) {
	return "plain text message", "TEST_SECOND_RETURN_CODE"
}

func emitFromPair() Carrier {
	var r Carrier
	var msg string
	msg, r.Code = pair()
	_ = msg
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
		root:        ".",
		pkgs:        []*packages.Package{pkg},
		carriers:    map[string]bool{"example.com/sample.Carrier": true},
		forwarders:  map[string]forwarder{},
		decls:       map[string]funcDecl{},
		fieldWrites: map[string][]fieldWrite{},
		nodes:       nodeMemo{memo: map[string]resolution{}, active: map[string]int{}},
		locals:      map[*types.Var][]Input{},
	}
	for _, decl := range file.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Body == nil {
			continue
		}
		d := funcDecl{pkg: pkg, file: file, decl: fd}
		s.decls[funcKey(d)] = d
	}
	emitDecl := s.decls["example.com/sample.emitFromPair"]
	var inv Inventory
	ast.Inspect(emitDecl.decl.Body, func(n ast.Node) bool {
		for _, em := range s.emissionsOf(pkg, n) {
			s.record(&inv, emitDecl, "example.com/sample.emitFromPair", "sample.go", n, em)
		}
		return true
	})
	if len(inv.Sites) != 1 {
		t.Fatalf("sites = %d (%+v), unresolved = %+v, want 1 site", len(inv.Sites), inv.Sites, inv.Unresolved)
	}
	if len(inv.Sites[0].Codes) != 1 || inv.Sites[0].Codes[0] != "TEST_SECOND_RETURN_CODE" {
		t.Fatalf("resolved codes = %v, want [TEST_SECOND_RETURN_CODE]", inv.Sites[0].Codes)
	}
}
