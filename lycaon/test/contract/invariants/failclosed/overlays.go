package failclosed

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const securityOverlayDir = "internal/securityoverlay"

var hostFileReads = map[string]bool{"ReadFile": true, "ReadDir": true, "Open": true}

func securityOverlaysOnlyTighten(r *invariants.Run) {
	config := r.TypedPackage("config").Types
	host, ok := config.Scope().Lookup("SecurityHost").(*types.Const)
	if !ok {
		r.Fatalf("config.SecurityHost is not a constant")
	}
	prefix := constant.StringVal(host.Val()) + "/"
	overlay := r.TypedPackage(securityOverlayDir).Types
	_, union := overlay.Scope().Lookup("Union").(*types.Func)
	_, add := overlay.Scope().Lookup("AddNew").(*types.Func)
	if !union || !add {
		r.Fatalf("missing security overlay merge functions")
	}
	selected := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if pkg.Types == overlay || pkg.Types == config {
			continue
		}
		readsHost := false
		catalogs := make(map[*ast.Ident]string)
		for id, obj := range pkg.Info.Uses {
			switch o := obj.(type) {
			case *types.Const:
				if o.Pkg() == config && o.Val().Kind() == constant.String && (o == host || strings.HasPrefix(constant.StringVal(o.Val()), prefix)) {
					catalogs[id] = o.Name()
				}
			case *types.Func:
				if o.Pkg() != nil && o.Pkg().Path() == "os" && hostFileReads[o.Name()] {
					readsHost = true
				}
			}
		}
		if !readsHost || len(catalogs) == 0 {
			continue
		}
		selected += len(catalogs)
		checkCatalogOwners(r, pkg, overlay, catalogs)
	}
	r.Expect(selected, "security catalog uses in packages reading host files")
}

func checkCatalogOwners(r *invariants.Run, pkg *invariants.TypedPackage, overlay *types.Package, catalogs map[*ast.Ident]string) {
	merged := mergedCatalogReaders(pkg, overlay)
	for i, file := range pkg.Syntax() {
		check := func(node ast.Node, owner string, fn *types.Func) {
			var uses []*ast.Ident
			bound := make(map[*ast.Ident]bool)
			ast.Inspect(node, func(n ast.Node) bool {
				switch e := n.(type) {
				case *ast.CallExpr:
					if typeutil.Callee(pkg.Info, e) == overlay.Scope().Lookup("AddNew") && len(e.Args) > 0 {
						bound[catalogArgument(e.Args[0])] = true
					}
				case *ast.Ident:
					if catalogs[e] != "" && !bound[e] {
						uses = append(uses, e)
					}
				}
				return true
			})
			for _, id := range uses {
				if len(uses) == 1 && merged[fn] {
					continue
				}
				key := pkg.Files[i].Rel + ":" + owner + ":" + catalogs[id]
				if !r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: key}) {
					r.ReportAt(id.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(id.Pos())}, "%s reads a security catalog alongside host files without a verified overlay merge", key)
				}
			}
		}
		for _, decl := range file.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				fn, _ := pkg.Info.Defs[d.Name].(*types.Func)
				check(d, invariants.FuncName(d), fn)
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch v := spec.(type) {
					case *ast.ValueSpec:
						check(v, v.Names[0].Name, nil)
					case *ast.TypeSpec:
						check(v, v.Name.Name, nil)
					}
				}
			}
		}
	}
}

// AddNew binds a named catalog path, optionally rendered through Rel.String.
func catalogArgument(expr ast.Expr) *ast.Ident {
	expr = ast.Unparen(expr)
	if call, ok := expr.(*ast.CallExpr); ok && len(call.Args) == 0 {
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "String" {
			expr = ast.Unparen(sel.X)
		}
	}
	if sel, ok := expr.(*ast.SelectorExpr); ok {
		return sel.Sel
	}
	id, _ := expr.(*ast.Ident)
	return id
}
