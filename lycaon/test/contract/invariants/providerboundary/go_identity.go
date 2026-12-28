package providerboundary

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var stringMatchFuncs = map[string]bool{
	"Contains":    true,
	"ContainsAny": true,
	"HasPrefix":   true,
	"HasSuffix":   true,
	"EqualFold":   true,
	"Index":       true,
	"LastIndex":   true,
	"CutPrefix":   true,
	"CutSuffix":   true,
	"Compare":     true,
}

func checkGoIdentityReads(r *invariants.Run) {
	pkgs := r.TypedPackages(invariants.Source...)
	var units []funcUnit
	checkedFiles := 0
	for _, pkg := range pkgs {
		if len(pkg.Files) == 0 || invariants.Under(pkg.Files[0], adapterPkgPrefix, providerKindPkgPrefix) {
			continue
		}
		for i, f := range pkg.Files {
			if f.IsTest || invariants.Under(f, adapterPkgPrefix, providerKindPkgPrefix) {
				continue
			}
			checkedFiles++
			for _, decl := range pkg.Syntax()[i].Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				obj, _ := pkg.Info.Defs[fn.Name].(*types.Func)
				units = append(units, funcUnit{pkg: pkg, file: f, decl: fn, obj: obj})
			}
		}
	}
	r.Expect(checkedFiles, "non-adapter production Go files")

	flow := buildIdentityFlow(r.Go().Module, units)
	for _, u := range units {
		tainted, mapLits := collectFuncState(u.pkg, u.decl, u.obj, flow)
		inspectFuncIdentityChecks(r, u.pkg, u.file, u.decl.Body, tainted, mapLits, flow)
	}
}

func inspectFuncIdentityChecks(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, body *ast.BlockStmt, tainted map[types.Object]string, mapLits map[types.Object]*ast.CompositeLit, flow *identityFlow) {
	ast.Inspect(body, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			checkBinaryIdentity(r, pkg, f, node, tainted, flow)
		case *ast.SwitchStmt:
			checkSwitchIdentity(r, pkg, f, node, tainted, flow)
		case *ast.CallExpr:
			checkStringsCallIdentity(r, pkg, f, node, tainted, flow)
		case *ast.IndexExpr:
			checkMapLiteralIdentity(r, pkg, f, node, tainted, mapLits, flow)
		}
		return true
	})
}

func checkBinaryIdentity(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, expr *ast.BinaryExpr, tainted map[types.Object]string, flow *identityFlow) {
	if expr.Op != token.EQL && expr.Op != token.NEQ {
		return
	}
	if src, ok := identityExprLabel(pkg, expr.X, tainted, flow); ok {
		if lit, ok := nonEmptyConstString(pkg.Info, expr.Y); ok {
			reportIdentityViolation(r, f, expr.Pos(), "%s compared against literal %q", src, lit)
		}
		return
	}
	if src, ok := identityExprLabel(pkg, expr.Y, tainted, flow); ok {
		if lit, ok := nonEmptyConstString(pkg.Info, expr.X); ok {
			reportIdentityViolation(r, f, expr.Pos(), "%s compared against literal %q", src, lit)
		}
	}
}

func checkSwitchIdentity(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, stmt *ast.SwitchStmt, tainted map[types.Object]string, flow *identityFlow) {
	if stmt.Tag == nil {
		return
	}
	src, ok := identityExprLabel(pkg, stmt.Tag, tainted, flow)
	if !ok {
		return
	}
	for _, item := range stmt.Body.List {
		clause, ok := item.(*ast.CaseClause)
		if !ok {
			continue
		}
		for _, cond := range clause.List {
			if lit, ok := nonEmptyConstString(pkg.Info, cond); ok {
				reportIdentityViolation(r, f, cond.Pos(), "switch on %s matches literal %q", src, lit)
				return
			}
		}
	}
}

func checkStringsCallIdentity(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, call *ast.CallExpr, tainted map[types.Object]string, flow *identityFlow) {
	res := r.ResolveCall(f, call)
	if !res.IsResolved() || res.Object.Pkg != "strings" {
		return
	}
	if !stringMatchFuncs[res.Object.Name] || len(call.Args) < 2 {
		return
	}
	src0, ok0 := identityExprLabel(pkg, call.Args[0], tainted, flow)
	src1, ok1 := identityExprLabel(pkg, call.Args[1], tainted, flow)
	if !ok0 && !ok1 {
		return
	}
	if ok0 {
		if lit, ok := nonEmptyConstString(pkg.Info, call.Args[1]); ok {
			reportIdentityViolation(r, f, call.Pos(), "strings.%s matches %s against %q", res.Object.Name, src0, lit)
			return
		}
		if res.Object.Name == "Contains" || res.Object.Name == "HasPrefix" || res.Object.Name == "HasSuffix" || res.Object.Name == "EqualFold" {
			reportIdentityViolation(r, f, call.Pos(), "strings.%s matches %s against dynamic pattern", res.Object.Name, src0)
		}
		return
	}
	if lit, ok := nonEmptyConstString(pkg.Info, call.Args[0]); ok {
		reportIdentityViolation(r, f, call.Pos(), "strings.%s matches %s against %q", res.Object.Name, src1, lit)
	}
}

func checkMapLiteralIdentity(r *invariants.Run, pkg *invariants.TypedPackage, f *invariants.GoFile, idx *ast.IndexExpr, tainted map[types.Object]string, mapLits map[types.Object]*ast.CompositeLit, flow *identityFlow) {
	src, ok := identityExprLabel(pkg, idx.Index, tainted, flow)
	if !ok {
		return
	}
	lit, ok := ast.Unparen(idx.X).(*ast.CompositeLit)
	if !ok {
		if id, isID := ast.Unparen(idx.X).(*ast.Ident); isID {
			if obj := pkg.Info.Uses[id]; obj != nil {
				lit = mapLits[obj]
			}
		}
	}
	if lit == nil {
		return
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := nonEmptyConstString(pkg.Info, kv.Key); ok {
			reportIdentityViolation(r, f, idx.Pos(), "%s indexes map literal containing key %q", src, key)
			return
		}
	}
}

func reportIdentityViolation(r *invariants.Run, f *invariants.GoFile, pos token.Pos, format string, args ...any) {
	if r.Exempt(invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}) {
		return
	}
	r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(pos)}, format, args...)
}
