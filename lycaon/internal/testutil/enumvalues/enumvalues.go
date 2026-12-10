// Package enumvalues lists the constants a package declares for one of its
// string types, read from the package source. Tests enumerate a vocabulary from
// its constant declarations instead of a second list that repeats them.
package enumvalues

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
)

// Of returns every constant of type T declared in T's package, in file and
// source order. Each must have a string literal value.
func Of[T ~string]() ([]T, error) {
	typ := reflect.TypeFor[T]()
	dir, err := packageDir(typ.PkgPath())
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var out []T
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		values, err := declared(fset, file, typ.Name())
		if err != nil {
			return nil, err
		}
		for _, value := range values {
			out = append(out, T(value))
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%s declares no constants of type %s", typ.PkgPath(), typ.Name())
	}
	return out, nil
}

func declared(fset *token.FileSet, file *ast.File, typeName string) ([]string, error) {
	var out []string
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			vs, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			if ident, ok := vs.Type.(*ast.Ident); !ok || ident.Name != typeName {
				continue
			}
			for i, name := range vs.Names {
				var lit *ast.BasicLit
				if i < len(vs.Values) {
					lit, _ = vs.Values[i].(*ast.BasicLit)
				}
				if lit == nil || lit.Kind != token.STRING {
					return nil, fmt.Errorf("%s: %s is not a string literal", fset.Position(name.Pos()), name.Name)
				}
				// The parser accepted the literal, so it unquotes.
				value, _ := strconv.Unquote(lit.Value)
				out = append(out, value)
			}
		}
	}
	return out, nil
}

// packageDir maps an import path to its directory in the module that holds
// the working directory.
func packageDir(importPath string) (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if module, ok := modulePath(filepath.Join(dir, "go.mod")); ok {
			rel, found := strings.CutPrefix(importPath, module)
			if !found || (rel != "" && !strings.HasPrefix(rel, "/")) {
				return "", fmt.Errorf("%s is outside module %s", importPath, module)
			}
			return filepath.Join(dir, filepath.FromSlash(rel)), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod above the working directory")
		}
		dir = parent
	}
}

func modulePath(goMod string) (string, bool) {
	data, err := os.ReadFile(goMod)
	if err != nil {
		return "", false
	}
	for line := range strings.Lines(string(data)) {
		if module, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.TrimSpace(module), true
		}
	}
	return "", false
}
