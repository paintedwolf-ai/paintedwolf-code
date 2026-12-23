package vocabtype

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

// recordLookupConsumers records `v, ok := x.F.M()` followed by, or used as the
// init of, `if !ok { ... }` that always returns an error, where M is a
// generated lookup method on F's vocabulary type.
func recordLookupConsumers(prog *invariants.Program, reg *Registry, pkg *invariants.TypedPackage, stmts []ast.Stmt, flows fieldFlows) {
	for i, stmt := range stmts {
		if guard, ok := stmt.(*ast.IfStmt); ok && guard.Init != nil {
			recordLookupConsumer(prog, reg, pkg, guard.Init, guard, flows)
			continue
		}
		if i+1 < len(stmts) {
			if guard, ok := stmts[i+1].(*ast.IfStmt); ok && guard.Init == nil {
				recordLookupConsumer(prog, reg, pkg, stmt, guard, flows)
			}
		}
	}
}

func recordLookupConsumer(prog *invariants.Program, reg *Registry, pkg *invariants.TypedPackage, init ast.Stmt, guard *ast.IfStmt, flows fieldFlows) {
	assign, ok := init.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != 2 || len(assign.Rhs) != 1 {
		return
	}
	call, ok := ast.Unparen(assign.Rhs[0]).(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return
	}
	method, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	field, vt, ok := vocabField(pkg, reg, method.X)
	if !ok {
		return
	}
	okIdent, ok := assign.Lhs[1].(*ast.Ident)
	if !ok || okIdent.Name == "_" {
		return
	}
	okObj := pkg.Info.Defs[okIdent]
	if okObj == nil {
		okObj = pkg.Info.Uses[okIdent]
	}
	if !negatesObject(pkg, guard.Cond, okObj) || !stmtsAlwaysReturnError(prog, pkg, guard.Body.List) {
		return
	}
	fn, _ := typeutil.Callee(pkg.Info, call).(*types.Func)
	if fn == nil {
		return
	}
	accepted, ok := generatedLookupKeys(prog, fn, vt)
	if !ok {
		return
	}
	flow := flows.of(field, vt)
	flow.consumers = append(flow.consumers, fieldConsumer{pos: call.Pos(), what: vt.Name + "." + fn.Name() + " lookup", accepted: accepted})
}

func negatesObject(pkg *invariants.TypedPackage, cond ast.Expr, obj types.Object) bool {
	not, ok := ast.Unparen(cond).(*ast.UnaryExpr)
	if !ok || not.Op != token.NOT || obj == nil {
		return false
	}
	id, ok := ast.Unparen(not.X).(*ast.Ident)
	return ok && pkg.Info.Uses[id] == obj
}

// generatedLookupKeys returns the constant keys of the package-level map that
// fn, a generated (T, bool) method on vt, indexes.
func generatedLookupKeys(prog *invariants.Program, fn *types.Func, vt *VocabType) (map[string]bool, bool) {
	sig := fn.Signature()
	if sig.Recv() == nil || !types.Identical(sig.Recv().Type(), vt.Named) || sig.Results().Len() != 2 ||
		!types.Identical(sig.Results().At(1).Type(), types.Typ[types.Bool]) {
		return nil, false
	}
	pkg := prog.Packages[fn.Pkg().Path()]
	if pkg == nil {
		return nil, false
	}
	for i, file := range pkg.Syntax() {
		if !isGeneratedGoFile(pkg.Files[i].Rel) {
			continue
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if ok && fd.Body != nil && pkg.Info.Defs[fd.Name] == fn {
				return indexedMapKeys(pkg, fd.Body)
			}
		}
	}
	return nil, false
}

func indexedMapKeys(pkg *invariants.TypedPackage, body *ast.BlockStmt) (map[string]bool, bool) {
	var lit *ast.CompositeLit
	ast.Inspect(body, func(n ast.Node) bool {
		if lit != nil {
			return false
		}
		index, ok := n.(*ast.IndexExpr)
		if !ok {
			return true
		}
		if id, ok := ast.Unparen(index.X).(*ast.Ident); ok {
			if v, ok := pkg.Info.Uses[id].(*types.Var); ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() {
				lit = packageMapLiteral(pkg, v)
			}
		}
		return true
	})
	if lit == nil {
		return nil, false
	}
	keys := map[string]bool{}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if tv, ok := pkg.Info.Types[kv.Key]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
			keys[constant.StringVal(tv.Value)] = true
		}
	}
	return keys, true
}

func packageMapLiteral(pkg *invariants.TypedPackage, v *types.Var) *ast.CompositeLit {
	if _, ok := v.Type().Underlying().(*types.Map); !ok {
		return nil
	}
	for _, file := range pkg.Syntax() {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for i, name := range vs.Names {
					if pkg.Info.Defs[name] == v && i < len(vs.Values) {
						lit, _ := ast.Unparen(vs.Values[i]).(*ast.CompositeLit)
						return lit
					}
				}
			}
		}
	}
	return nil
}
