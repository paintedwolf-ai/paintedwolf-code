// Package refusalwrites holds the contract that refusals are extracted from
// errors only through toolrejection.AsToolReject (which returns a copy).
package refusalwrites

import (
	"go/ast"
	"go/types"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const refusalPackage = "internal/toolrejection"

// Family is the rule table for refusal extraction.
var Family = invariants.Family{Name: "refusalwrites", Invariants: []invariants.Invariant{{
	Name:    "refusals-are-changed-only-as-copies",
	Claim:   "Outside internal/toolrejection, code extracts *toolrejection.ToolReject from errors only through toolrejection.AsToolReject so every caller receives an isolated copy.",
	Anchors: []invariants.Anchor{invariants.Decl(refusalPackage, "ToolReject"), invariants.Func(refusalPackage, "AsToolReject")},
	Check: func(r *invariants.Run) {
		rejectPkg := r.TypedPackage(refusalPackage).Types
		reject := rejectPkg.Scope().Lookup("ToolReject").Type().(*types.Named)
		modulePrefix := strings.TrimSuffix(rejectPkg.Path(), refusalPackage)
		for _, pkg := range r.Types().Packages {
			if pkg == nil || pkg.Types == nil || pkg.Info == nil {
				continue
			}
			if pkg.Types == rejectPkg || !strings.HasPrefix(pkg.Types.Path(), modulePrefix) {
				continue
			}
			for _, file := range pkg.Syntax {
				checkFile(r, pkg, file, reject)
			}
		}
	},
}}}

func checkFile(r *invariants.Run, pkg *invariants.TypedPackage, file *ast.File, reject *types.Named) {
	funcName := pkg.Types.Path()
	var walk func(ast.Node, string)
	walk = func(n ast.Node, fn string) {
		if n == nil {
			return
		}
		switch node := n.(type) {
		case *ast.FuncDecl:
			fn = pkg.Types.Path() + "." + node.Name.Name
			if node.Recv != nil && len(node.Recv.List) > 0 {
				fn = pkg.Types.Path() + "." + receiverName(node.Recv.List[0].Type) + "." + node.Name.Name
			}
		case *ast.CallExpr:
			checkCall(r, pkg, node, fn, reject)
		case *ast.TypeAssertExpr:
			if node.Type != nil && matchesToolRejectPtr(pkg.Info.TypeOf(node.Type), reject) {
				r.ReportAt(node.Pos(), fn, "%s extracts *toolrejection.ToolReject by type assertion; use toolrejection.AsToolReject", fn)
			}
		case *ast.TypeSwitchStmt:
			for _, stmt := range node.Body.List {
				cc, ok := stmt.(*ast.CaseClause)
				if !ok {
					continue
				}
				for _, expr := range cc.List {
					if matchesToolRejectPtr(pkg.Info.TypeOf(expr), reject) {
						r.ReportAt(expr.Pos(), fn, "%s extracts *toolrejection.ToolReject by type switch; use toolrejection.AsToolReject", fn)
					}
				}
			}
		}
		ast.Inspect(n, func(child ast.Node) bool {
			if child == nil || child == n {
				return true
			}
			walk(child, fn)
			return false
		})
	}
	walk(file, funcName)
}

func checkCall(r *invariants.Run, pkg *invariants.TypedPackage, call *ast.CallExpr, fn string, reject *types.Named) {
	id := callIdent(call.Fun)
	if id == nil {
		return
	}
	obj, ok := pkg.Info.Uses[id].(*types.Func)
	if !ok || obj.Pkg() == nil || obj.Pkg().Path() != "errors" {
		return
	}
	switch obj.Name() {
	case "As":
		if len(call.Args) < 2 {
			return
		}
		ptr, ok := types.Unalias(pkg.Info.TypeOf(call.Args[1])).(*types.Pointer)
		if ok && matchesToolRejectPtr(ptr.Elem(), reject) {
			r.ReportAt(call.Pos(), fn, "%s extracts *toolrejection.ToolReject with errors.As; use toolrejection.AsToolReject", fn)
		}
	case "AsType":
		if inst, ok := pkg.Info.Instances[id]; ok && inst.TypeArgs != nil && inst.TypeArgs.Len() > 0 {
			if matchesToolRejectPtr(inst.TypeArgs.At(0), reject) {
				r.ReportAt(call.Pos(), fn, "%s extracts *toolrejection.ToolReject with errors.AsType; use toolrejection.AsToolReject", fn)
			}
		}
	}
}

func callIdent(fun ast.Expr) *ast.Ident {
	switch f := fun.(type) {
	case *ast.Ident:
		return f
	case *ast.SelectorExpr:
		return f.Sel
	case *ast.IndexExpr:
		return callIdent(f.X)
	case *ast.IndexListExpr:
		return callIdent(f.X)
	}
	return nil
}

func receiverName(expr ast.Expr) string {
	switch e := expr.(type) {
	case *ast.StarExpr:
		return "(*" + receiverName(e.X) + ")"
	case *ast.Ident:
		return e.Name
	case *ast.IndexExpr:
		return receiverName(e.X)
	case *ast.IndexListExpr:
		return receiverName(e.X)
	}
	return ""
}

// matchesToolRejectPtr reports whether typ is, aliases, has underlying type, or
// is a type parameter whose constraint permits *toolrejection.ToolReject.
func matchesToolRejectPtr(typ types.Type, reject *types.Named) bool {
	return matchesToolRejectPtrSeen(typ, reject, map[types.Type]bool{})
}

func matchesToolRejectPtrSeen(typ types.Type, reject *types.Named, seen map[types.Type]bool) bool {
	if typ == nil {
		return false
	}
	typ = types.Unalias(typ)
	if seen[typ] {
		return false
	}
	seen[typ] = true
	switch t := typ.(type) {
	case *types.Pointer:
		return isToolRejectType(t.Elem(), reject, seen)
	case *types.Named:
		return matchesToolRejectPtrSeen(t.Underlying(), reject, seen)
	case *types.TypeParam:
		return constraintMatchesToolRejectPtr(t.Constraint(), reject, seen)
	}
	return false
}

func isToolRejectType(typ types.Type, reject *types.Named, seen map[types.Type]bool) bool {
	if typ == nil {
		return false
	}
	typ = types.Unalias(typ)
	switch t := typ.(type) {
	case *types.Named:
		return t.Obj() == reject.Obj()
	case *types.TypeParam:
		return constraintMatchesToolReject(t.Constraint(), reject, seen)
	}
	return false
}

func constraintMatchesToolRejectPtr(c types.Type, reject *types.Named, seen map[types.Type]bool) bool {
	iface, ok := types.Unalias(c).Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for i := range iface.NumEmbeddeds() {
		emb := types.Unalias(iface.EmbeddedType(i))
		if union, ok := emb.(*types.Union); ok {
			for j := range union.Len() {
				if matchesToolRejectPtrSeen(union.Term(j).Type(), reject, seen) {
					return true
				}
			}
			continue
		}
		if matchesToolRejectPtrSeen(emb, reject, seen) || constraintMatchesToolRejectPtr(emb, reject, seen) {
			return true
		}
	}
	return false
}

func constraintMatchesToolReject(c types.Type, reject *types.Named, seen map[types.Type]bool) bool {
	iface, ok := types.Unalias(c).Underlying().(*types.Interface)
	if !ok {
		return false
	}
	for i := range iface.NumEmbeddeds() {
		emb := types.Unalias(iface.EmbeddedType(i))
		if union, ok := emb.(*types.Union); ok {
			for j := range union.Len() {
				if isToolRejectType(union.Term(j).Type(), reject, seen) {
					return true
				}
			}
			continue
		}
		if isToolRejectType(emb, reject, seen) || constraintMatchesToolReject(emb, reject, seen) {
			return true
		}
	}
	return false
}
