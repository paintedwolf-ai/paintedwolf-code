// Package vocabtype holds structural invariants that discover generated closed
// string-enum vocabulary types and verify that callers use declared constants,
// handle every member exhaustively without silent defaults, and never write a
// member into a struct field that a fail-closed reader of the field refuses.
package vocabtype

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// VocabType describes one compiler-resolved closed string-enum vocabulary type.
type VocabType struct {
	Key      string
	PkgPath  string
	Name     string
	Named    *types.Named
	Members  map[string]string
	ConstIDs map[string]bool
}

// SortedValues returns all declared string values of v in lexical order.
func (v *VocabType) SortedValues() []string {
	out := make([]string, 0, len(v.Members))
	for val := range v.Members {
		out = append(out, val)
	}
	slices.Sort(out)
	return out
}

// Registry holds every discovered vocabulary type in the typed program.
type Registry struct {
	Types  []*VocabType
	ByType map[*types.Named]*VocabType
	ByKey  map[string]*VocabType
}

// Lookup resolves a Go type (unwrapping type aliases and pointer indirection)
// to its VocabType.
func (reg *Registry) Lookup(t types.Type) (*VocabType, bool) {
	if t == nil {
		return nil, false
	}
	for {
		t = types.Unalias(t)
		ptr, ok := t.(*types.Pointer)
		if !ok {
			break
		}
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok {
		return nil, false
	}
	v, ok := reg.ByType[named]
	return v, ok
}

// Discover resolves every generated closed string-enum vocabulary type in the
// typed program once per corpus and caches the result across rules.
func Discover(r *invariants.Run) *Registry {
	reg := invariants.FamilyPart(r.Corpus, "vocab-type registry", func() (*Registry, error) {
		return buildRegistry(r.Types()), nil
	})
	r.Expect(len(reg.Types), "discovered generated vocabulary types")
	return reg
}

func buildRegistry(prog *invariants.Program) *Registry {
	reg := &Registry{
		ByType: map[*types.Named]*VocabType{},
		ByKey:  map[string]*VocabType{},
	}
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || pkg.Types == nil {
			continue
		}
		genTypeNames := generatedStringTypeNames(pkg)
		if len(genTypeNames) == 0 {
			continue
		}
		scope := pkg.Types.Scope()
		for _, typeName := range genTypeNames {
			obj, ok := scope.Lookup(typeName).(*types.TypeName)
			if !ok || !obj.Exported() {
				continue
			}
			named, ok := obj.Type().(*types.Named)
			if !ok || !isStringUnderlying(named) {
				continue
			}
			members, constIDs := collectTypedStringConsts(scope, named)
			if len(members) < 2 {
				continue
			}
			key := pkg.Path + "." + typeName
			vt := &VocabType{
				Key:      key,
				PkgPath:  pkg.Path,
				Name:     typeName,
				Named:    named,
				Members:  members,
				ConstIDs: constIDs,
			}
			reg.Types = append(reg.Types, vt)
			reg.ByType[named] = vt
			reg.ByKey[key] = vt
		}
	}
	slices.SortFunc(reg.Types, func(a, b *VocabType) int {
		return strings.Compare(a.Key, b.Key)
	})
	return reg
}

func generatedStringTypeNames(pkg *invariants.TypedPackage) []string {
	var names []string
	seen := map[string]bool{}
	for i, f := range pkg.Files {
		if !isGeneratedGoFile(f.Rel) {
			continue
		}
		syntax := pkg.Syntax()[i]
		for _, decl := range syntax.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok || ts.Assign.IsValid() || !ts.Name.IsExported() {
					continue
				}
				if id, ok := ts.Type.(*ast.Ident); ok && id.Name == "string" {
					if !seen[ts.Name.Name] {
						seen[ts.Name.Name] = true
						names = append(names, ts.Name.Name)
					}
				}
			}
		}
	}
	slices.Sort(names)
	return names
}

func isGeneratedGoFile(rel string) bool {
	return strings.HasSuffix(rel, ".generated.go")
}

func isStringUnderlying(named *types.Named) bool {
	basic, ok := named.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.String
}

func collectTypedStringConsts(scope *types.Scope, named *types.Named) (map[string]string, map[string]bool) {
	members := map[string]string{}
	constIDs := map[string]bool{}
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || !types.Identical(c.Type(), named) {
			continue
		}
		if c.Val().Kind() != constant.String {
			continue
		}
		val := constant.StringVal(c.Val())
		if val == "" {
			continue
		}
		if _, exists := members[val]; !exists {
			members[val] = name
		}
		constIDs[name] = true
	}
	return members, constIDs
}

// unwrappedVocabExpr returns the VocabType of expr, also recognizing explicit
// string(v) conversions where v has a VocabType.
func unwrappedVocabExpr(pkg *invariants.TypedPackage, reg *Registry, expr ast.Expr) (*VocabType, bool) {
	expr = ast.Unparen(expr)
	if tv, ok := pkg.Info.Types[expr]; ok {
		if vt, found := reg.Lookup(tv.Type); found {
			return vt, true
		}
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return nil, false
	}
	if tv, ok := pkg.Info.Types[call.Fun]; ok && tv.IsType() {
		if basic, ok := tv.Type.Underlying().(*types.Basic); ok && basic.Kind() == types.String {
			if argTV, ok := pkg.Info.Types[call.Args[0]]; ok {
				return reg.Lookup(argTV.Type)
			}
		}
	}
	return nil, false
}

// nonEmptyStringLit extracts a non-empty string literal value from expr,
// including direct string literals and explicit VocabType("literal") casts.
func nonEmptyStringLit(pkg *invariants.TypedPackage, expr ast.Expr) (string, token.Pos, bool) {
	expr = ast.Unparen(expr)
	if s, ok := invariants.LiteralString(expr); ok && s != "" {
		return s, expr.Pos(), true
	}
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return "", token.NoPos, false
	}
	if tv, ok := pkg.Info.Types[call.Fun]; ok && tv.IsType() {
		if s, ok := invariants.LiteralString(call.Args[0]); ok && s != "" {
			return s, call.Args[0].Pos(), true
		}
	}
	return "", token.NoPos, false
}
