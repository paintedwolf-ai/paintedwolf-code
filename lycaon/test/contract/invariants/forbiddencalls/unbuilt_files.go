package forbiddencalls

import (
	"go/ast"
	"go/types"
	"path"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// builtFiles names the files in this host's typed program. The others belong to
// another platform and are read from syntax.
func builtFiles(r *invariants.Run) map[string]bool {
	return invariants.RunPart(r, "files built on this host", func(r *invariants.Run) (map[string]bool, error) {
		built := map[string]bool{}
		for _, pkg := range r.TypedPackages(invariants.Source...) {
			for _, f := range pkg.Files {
				built[f.Rel] = true
			}
		}
		return built, nil
	})
}

// qualifier returns the import path of a package-qualified name in a file with
// no types. Asking the resolver would record every method call as unresolved.
func qualifier(r *invariants.Run, f *invariants.GoFile, sel *ast.SelectorExpr) (string, bool) {
	x, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok {
		return "", false
	}
	importPath, ok := packageUses(r, f)[r.Go().Fset.Position(x.Pos()).Offset]
	return importPath, ok
}

// packageUses maps the offset of each name that refers to an import to the
// import's path. The type checker applies Go's scopes, so a local variable
// that shares a package's name counts only where it is in scope. Its errors
// are expected: the imports are empty and the rest of the package is absent.
func packageUses(r *invariants.Run, f *invariants.GoFile) map[int]string {
	return invariants.RunPart(r, "package uses in "+f.Rel, func(r *invariants.Run) (map[int]string, error) {
		fset := r.Go().Fset
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: emptyPackages(packageNames(r)), Error: func(error) {}}
		_, _ = conf.Check(f.Pkg, fset, []*ast.File{f.Syntax()}, info)
		uses := map[int]string{}
		for id, obj := range info.Uses {
			if pkg, ok := obj.(*types.PkgName); ok {
				uses[fset.Position(id.Pos()).Offset] = pkg.Imported().Path()
			}
		}
		return uses, nil
	})
}

// emptyPackages imports a package as its name alone.
type emptyPackages map[string]string

func (names emptyPackages) Import(importPath string) (*types.Package, error) {
	name := names[importPath]
	if name == "" {
		name = path.Base(importPath)
	}
	pkg := types.NewPackage(importPath, name)
	pkg.MarkComplete()
	return pkg, nil
}

func packageNames(r *invariants.Run) map[string]string {
	return invariants.RunPart(r, "package names", func(r *invariants.Run) (map[string]string, error) {
		names := map[string]string{}
		for _, f := range r.Go().Files() {
			if !f.IsTest {
				names[f.Pkg] = f.PkgName
			}
		}
		return names, nil
	})
}
