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
	return invariants.FamilyRunPart(r, "files built on this host", func(r *invariants.Run) (map[string]bool, error) {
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
	importPath, ok := namesOf(r, f).imports[r.Go().Fset.Position(x.Pos()).Offset]
	return importPath, ok
}

// fileNames says what names in one file refer to, by the name's offset.
type fileNames struct {
	imports   map[int]string
	variables map[int]bool
}

// namesOf reads one file without its package. The type checker applies Go's
// scopes, so a local variable that shares the name of an import or a constant
// counts only where it is in scope. Its errors are expected: the imports are
// empty and the rest of the package is absent.
func namesOf(r *invariants.Run, f *invariants.GoFile) fileNames {
	return invariants.FamilyRunPart(r, "names in "+f.Rel, func(r *invariants.Run) (fileNames, error) {
		fset := r.Go().Fset
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
		conf := types.Config{Importer: emptyPackages(packageNames(r)), Error: func(error) {}}
		_, _ = conf.Check(f.Pkg, fset, []*ast.File{f.Syntax()}, info)
		names := fileNames{imports: map[int]string{}, variables: map[int]bool{}}
		for id, obj := range info.Uses {
			switch obj := obj.(type) {
			case *types.PkgName:
				names.imports[fset.Position(id.Pos()).Offset] = obj.Imported().Path()
			case *types.Var:
				names.variables[fset.Position(id.Pos()).Offset] = true
			}
		}
		return names, nil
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
	return invariants.FamilyRunPart(r, "package names", func(r *invariants.Run) (map[string]string, error) {
		names := map[string]string{}
		for _, f := range r.Go().Files() {
			if !f.IsTest {
				names[f.Pkg] = f.PkgName
			}
		}
		return names, nil
	})
}
