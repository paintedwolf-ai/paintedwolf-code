package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// productMain imports every package that ships in the engine. A package that
// it does not reach serves tests or development.
const productMain = "cmd/lycaon"

var askedInterfaces = []invariants.Invariant{{
	Name:    "asked-interfaces-are-implemented",
	Claim:   "Code that asks a value for an interface skips a step when the answer is no, so a type that ships must implement every interface this module declares and asks for.",
	Anchors: []invariants.Anchor{invariants.Dir("lycaon/" + productMain)},
	Check: func(r *invariants.Run) {
		pkgs, dependencies := shippedPackages(r)
		implementers := append(usedTypes(pkgs), declaredTypes(dependencies)...)
		asks := 0
		for _, pkg := range pkgs {
			for _, f := range pkg.Files {
				eachAskedInterface(r, pkg.Info, f.Syntax(), func(pos token.Pos, asked types.Type) {
					asks++
					if !implementedBy(implementers, asked) {
						r.ReportAt(pos, f.Site(pos), "asks for %s, which no type that ships implements; remove the question and what depends on it", types.TypeString(asked, nil))
					}
				})
			}
		}
		r.Expect(asks, "interfaces asked for")
	},
}}

// shippedPackages returns the packages that the engine is built from: those of
// this module, and its dependencies.
func shippedPackages(r *invariants.Run) (own []*invariants.TypedPackage, dependencies []*types.Package) {
	reached := map[*types.Package]bool{}
	var visit func(*types.Package)
	visit = func(pkg *types.Package) {
		if reached[pkg] {
			return
		}
		reached[pkg] = true
		if !inModule(r, pkg) {
			dependencies = append(dependencies, pkg)
		}
		for _, dep := range pkg.Imports() {
			visit(dep)
		}
	}
	visit(r.TypedPackage(productMain).Types)
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		if reached[pkg.Types] {
			own = append(own, pkg)
		}
	}
	return own, dependencies
}

func inModule(r *invariants.Run, pkg *types.Package) bool {
	return strings.HasPrefix(pkg.Path(), r.Go().Module+"/")
}

func declaredTypes(pkgs []*types.Package) []*types.Named {
	var out []*types.Named
	for _, pkg := range pkgs {
		for _, name := range pkg.Scope().Names() {
			if obj, ok := pkg.Scope().Lookup(name).(*types.TypeName); ok {
				if named, ok := types.Unalias(obj.Type()).(*types.Named); ok && !types.IsInterface(named) && named.TypeParams().Len() == 0 {
					out = append(out, named)
				}
			}
		}
	}
	return out
}

// usedTypes returns the declared types that product code names outside their
// own methods, and the instances of generic ones. A type that only tests name
// does not count.
func usedTypes(pkgs []*invariants.TypedPackage) []*types.Named {
	var out []*types.Named
	seen := map[*types.TypeName]bool{}
	for _, pkg := range pkgs {
		receivers := map[*ast.Ident]bool{}
		for _, f := range pkg.Files {
			f.Funcs(func(fn *ast.FuncDecl) {
				if fn.Recv != nil {
					ast.Inspect(fn.Recv, func(n ast.Node) bool {
						if id, ok := n.(*ast.Ident); ok {
							receivers[id] = true
						}
						return true
					})
				}
			})
		}
		for id, obj := range pkg.Info.Uses {
			name, ok := obj.(*types.TypeName)
			if !ok || receivers[id] || seen[name] {
				continue
			}
			seen[name] = true
			if named, ok := types.Unalias(name.Type()).(*types.Named); ok && !types.IsInterface(named) && named.TypeParams().Len() == 0 {
				out = append(out, named)
			}
		}
		for _, instance := range pkg.Info.Instances {
			if named, ok := instance.Type.(*types.Named); ok && !types.IsInterface(named) {
				out = append(out, named)
			}
		}
	}
	return out
}

func implementedBy(candidates []*types.Named, asked types.Type) bool {
	contract := asked.Underlying().(*types.Interface)
	for _, named := range candidates {
		if types.Implements(types.NewPointer(named), contract) {
			return true
		}
	}
	return false
}

// eachAskedInterface visits each interface that this module declares, by name or
// in place, in a type assertion or a case of a type switch. An interface that a
// dependency declares is that dependency's promise.
func eachAskedInterface(r *invariants.Run, info *types.Info, file *ast.File, visit func(token.Pos, types.Type)) {
	ask := func(expr ast.Expr) {
		if expr == nil {
			return
		}
		typ := info.TypeOf(expr)
		if _, generic := typ.(*types.TypeParam); typ == nil || generic {
			return
		}
		if named, ok := types.Unalias(typ).(*types.Named); ok && (named.Obj().Pkg() == nil || !inModule(r, named.Obj().Pkg())) {
			return
		}
		if contract, ok := typ.Underlying().(*types.Interface); ok && contract.NumMethods() > 0 {
			visit(expr.Pos(), typ)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.TypeAssertExpr:
			ask(node.Type)
		case *ast.TypeSwitchStmt:
			for _, clause := range node.Body.List {
				for _, expr := range clause.(*ast.CaseClause).List {
					ask(expr)
				}
			}
		}
		return true
	})
}
