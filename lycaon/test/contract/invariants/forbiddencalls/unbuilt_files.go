package forbiddencalls

import (
	"go/ast"
	"path"
	"strconv"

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

// qualifier returns the import path of a package-qualified name. In a file
// without types, asking the resolver would record every method call as
// unresolved, so the file's own imports answer.
func qualifier(r *invariants.Run, f *invariants.GoFile, sel *ast.SelectorExpr) (string, bool) {
	x, ok := ast.Unparen(sel.X).(*ast.Ident)
	if !ok {
		return "", false
	}
	for _, spec := range f.Syntax().Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		r.Must(err)
		name := packageNames(r)[importPath]
		if name == "" {
			name = path.Base(importPath)
		}
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == x.Name {
			return importPath, true
		}
	}
	return "", false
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
