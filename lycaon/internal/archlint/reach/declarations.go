package reach

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/internal/archlint"

	"golang.org/x/tools/go/packages"
	"golang.org/x/tools/go/ssa"
)

// KindUnusedDecl marks a package-level constant, variable or type that no
// reached function and no other declaration names.
const KindUnusedDecl = "unused-declaration"

// scanDeclarations records the package-level constants, variables and types of
// the reported packages and which of them live code names.
func scanDeclarations(prog *ssa.Program, initial []*packages.Package, cfg Config, root archlint.Root, reached map[token.Position]bool, p *pass) {
	packages.Visit(initial, nil, func(pkg *packages.Package) {
		if !cfg.reported(pkg.PkgPath) {
			return
		}
		for _, file := range pkg.Syntax {
			generated := ast.IsGenerated(file)
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok {
					if generated || reached[prog.Fset.Position(fn.Name.Pos())] {
						p.recordUses(pkg, fn)
					}
					continue
				}
				p.recordUses(pkg, decl)
				if !generated {
					p.recordDeclared(prog.Fset, pkg, decl.(*ast.GenDecl), root)
				}
			}
		}
	})
}

func (p *pass) recordUses(pkg *packages.Package, node ast.Node) {
	ast.Inspect(node, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if obj := pkg.TypesInfo.Uses[id]; packageLevel(obj) {
				p.used[declKey(obj)] = true
			}
		}
		return true
	})
}

func (p *pass) recordDeclared(fset *token.FileSet, pkg *packages.Package, decl *ast.GenDecl, root archlint.Root) {
	// Removing one member of an iota block renumbers the others.
	if decl.Tok == token.CONST && countsWithIota(pkg, decl) {
		return
	}
	for _, spec := range decl.Specs {
		var names []*ast.Ident
		switch s := spec.(type) {
		case *ast.TypeSpec:
			names = []*ast.Ident{s.Name}
		case *ast.ValueSpec:
			names = s.Names
		}
		for _, name := range names {
			obj := pkg.TypesInfo.Defs[name]
			if name.Name == "_" || !packageLevel(obj) {
				continue
			}
			key := declKey(obj)
			p.declared[key] = archlint.Finding{
				Kind: KindUnusedDecl, Key: key, Pos: root.Pos(fset.Position(name.Pos())),
				Message: "nothing outside tests uses " + key,
			}
		}
	}
}

func countsWithIota(pkg *packages.Package, decl *ast.GenDecl) bool {
	found := false
	ast.Inspect(decl, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok && pkg.TypesInfo.Uses[id] == types.Universe.Lookup("iota") {
			found = true
		}
		return !found
	})
	return found
}

func packageLevel(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

func declKey(obj types.Object) string { return obj.Pkg().Path() + "." + obj.Name() }

// unusedDeclarations reports a declaration no GOOS uses.
func unusedDeclarations(passes []*pass) []archlint.Finding {
	found := map[string]archlint.Finding{}
	for _, p := range passes {
		for key, f := range p.declared {
			found[key] = f
		}
	}
	for _, p := range passes {
		for key := range p.used {
			delete(found, key)
		}
	}
	out := make([]archlint.Finding, 0, len(found))
	for _, f := range found {
		out = append(out, f)
	}
	return out
}
