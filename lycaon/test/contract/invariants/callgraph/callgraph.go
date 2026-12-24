// Package callgraph resolves the calls of a module's production code through
// go/types, with interface calls fanned out to the module's implementations.
package callgraph

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Program indexes the type-checked module for call resolution.
type Program struct {
	Fset *token.FileSet
	// Scanned holds the packages below internal.
	Scanned []*invariants.TypedPackage
	// byMethod indexes the module's concrete named types by method name.
	byMethod map[string][]*types.Named
	impls    map[implKey][]*types.Func
}

type implKey struct {
	iface  *types.Interface
	method string
}

// New indexes the module's internal and pkg packages; the scan covers
// internal.
func New(typed *invariants.Program, module string) *Program {
	prog := &Program{Fset: typed.Fset, byMethod: map[string][]*types.Named{}, impls: map[implKey][]*types.Func{}}
	for _, path := range typed.Order {
		pkg := typed.Packages[path]
		if !strings.HasPrefix(path, module+"/internal/") && !strings.HasPrefix(path, module+"/pkg/") {
			continue
		}
		prog.indexMethods(pkg.Types)
		if strings.HasPrefix(path, module+"/internal/") {
			prog.Scanned = append(prog.Scanned, pkg)
		}
	}
	return prog
}

func (prog *Program) indexMethods(pkg *types.Package) {
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		tn, ok := scope.Lookup(name).(*types.TypeName)
		if !ok || tn.IsAlias() {
			continue
		}
		named, ok := tn.Type().(*types.Named)
		if !ok || types.IsInterface(named) || named.TypeParams().Len() > 0 {
			continue
		}
		mset := types.NewMethodSet(types.NewPointer(named))
		for i := range mset.Len() {
			method := mset.At(i).Obj().Name()
			prog.byMethod[method] = append(prog.byMethod[method], named)
		}
	}
}

// Targets resolves one call to the functions it can run.
func (prog *Program) Targets(r *invariants.Run, file *invariants.GoFile, info *types.Info, call *ast.CallExpr) []*types.Func {
	// Ask the run first so any unresolved call is recorded on r before fanning
	// out interface receivers.
	r.ResolveCall(file, call)
	fun := ast.Unparen(call.Fun)
	switch index := fun.(type) {
	case *ast.IndexExpr:
		fun = index.X
	case *ast.IndexListExpr:
		fun = index.X
	}
	var obj types.Object
	var recv types.Type
	switch fun := fun.(type) {
	case *ast.Ident:
		obj = info.Uses[fun]
	case *ast.SelectorExpr:
		if sel := info.Selections[fun]; sel != nil {
			obj, recv = sel.Obj(), sel.Recv()
		} else {
			obj = info.Uses[fun.Sel]
		}
	}
	fn, ok := obj.(*types.Func)
	if !ok {
		return nil
	}
	fn = fn.Origin()
	if recv == nil || !types.IsInterface(recv) {
		return []*types.Func{fn}
	}
	iface, ok := recv.Underlying().(*types.Interface)
	if !ok {
		return nil
	}
	return prog.implementations(iface, fn.Name())
}

// implementations are the module's methods an interface call can dispatch
// to (class-hierarchy analysis over the scanned module's named types).
func (prog *Program) implementations(iface *types.Interface, method string) []*types.Func {
	key := implKey{iface: iface, method: method}
	if out, ok := prog.impls[key]; ok {
		return out
	}
	var out []*types.Func
	seen := map[*types.Func]bool{}
	for _, named := range prog.byMethod[method] {
		ptr := types.NewPointer(named)
		if !types.Implements(named, iface) && !types.Implements(ptr, iface) {
			continue
		}
		obj, _, _ := types.LookupFieldOrMethod(ptr, true, named.Obj().Pkg(), method)
		if fn, ok := obj.(*types.Func); ok && !seen[fn.Origin()] {
			seen[fn.Origin()] = true
			out = append(out, fn.Origin())
		}
	}
	prog.impls[key] = out
	return out
}
