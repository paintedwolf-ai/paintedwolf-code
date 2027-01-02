package vocabtype

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

// checkVocabExhaustiveness reports switches over vocab-typed values that neither
// cover every member nor fail closed on every reachable default path, default
// clauses that silently return or assign a member of the same vocab, and
// empty-value checks that silently assign a vocab member.
func checkVocabExhaustiveness(r *invariants.Run) {
	reg := Discover(r)
	prog := r.Types()
	scanned := 0
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || pkg.Info == nil {
			continue
		}
		for i, f := range pkg.Files {
			if isGeneratedGoFile(f.Rel) {
				continue
			}
			scanned++
			scanFileExhaustiveness(r, reg, prog, pkg, f, pkg.Syntax()[i])
		}
	}
	r.Expect(scanned, "non-generated Go files scanned for vocab exhaustiveness")
}

func scanFileExhaustiveness(r *invariants.Run, reg *Registry, prog *invariants.Program, pkg *invariants.TypedPackage, f *invariants.GoFile, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SwitchStmt:
			checkVocabSwitch(r, reg, prog, pkg, f, node)
		case *ast.IfStmt:
			checkEmptyVocabDefault(r, reg, pkg, f, node)
		}
		return true
	})
}

func checkVocabSwitch(r *invariants.Run, reg *Registry, prog *invariants.Program, pkg *invariants.TypedPackage, f *invariants.GoFile, stmt *ast.SwitchStmt) {
	if stmt.Tag == nil || stmt.Body == nil {
		return
	}
	vt, ok := unwrappedVocabExpr(pkg, reg, stmt.Tag)
	if !ok {
		return
	}
	covered := map[string]bool{}
	var defaultClause *ast.CaseClause
	var emptyCaseClause *ast.CaseClause
	for _, raw := range stmt.Body.List {
		clause, ok := raw.(*ast.CaseClause)
		if !ok {
			continue
		}
		if clause.List == nil {
			defaultClause = clause
			continue
		}
		for _, expr := range clause.List {
			if isEmptyStringLit(expr) {
				emptyCaseClause = clause
			}
			if val, ok := vocabMemberValue(pkg, expr, vt); ok {
				covered[val] = true
			}
		}
	}

	if emptyCaseClause != nil {
		if defaulted, pos, ok := defaultAssignsOrReturnsMember(pkg, emptyCaseClause, vt); ok {
			r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}, "empty case on %s silently defaults to vocab member %q", vt.Name, defaulted)
			return
		}
	}

	if defaultClause != nil {
		if defaulted, pos, ok := defaultAssignsOrReturnsMember(pkg, defaultClause, vt); ok {
			r.ReportAt(pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(pos)}, "switch default on %s silently defaults to vocab member %q", vt.Name, defaulted)
			return
		}
	}

	var missing []string
	for _, val := range vt.SortedValues() {
		if !covered[val] {
			missing = append(missing, val)
		}
	}
	if len(missing) == 0 {
		return
	}
	if defaultClause != nil && stmtsAlwaysReturnError(prog, pkg, defaultClause.Body) {
		return
	}
	preview := formatMissingPreview(missing)
	if defaultClause == nil {
		r.ReportAt(stmt.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(stmt.Pos())}, "switch on %s omits %d member(s) (%s) without a fail-closed default", vt.Name, len(missing), preview)
		return
	}
	r.ReportAt(defaultClause.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(defaultClause.Pos())}, "switch on %s omits %d member(s) (%s) and default does not return a non-nil error on every reachable path", vt.Name, len(missing), preview)
}

func checkEmptyVocabDefault(r *invariants.Run, reg *Registry, pkg *invariants.TypedPackage, f *invariants.GoFile, stmt *ast.IfStmt) {
	target, vt, ok := emptyVocabComparison(pkg, reg, stmt.Cond)
	if !ok || stmt.Body == nil {
		return
	}
	for _, bodyStmt := range stmt.Body.List {
		assign, ok := bodyStmt.(*ast.AssignStmt)
		if !ok || assign.Tok != token.ASSIGN || len(assign.Lhs) != len(assign.Rhs) {
			continue
		}
		for i, lhs := range assign.Lhs {
			if !sameExprTarget(pkg, lhs, target) {
				continue
			}
			if val, ok := vocabMemberValue(pkg, assign.Rhs[i], vt); ok {
				r.ReportAt(assign.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(assign.Pos())}, "empty check on %s silently defaults to vocab member %q", vt.Name, val)
			}
		}
	}
}

func emptyVocabComparison(pkg *invariants.TypedPackage, reg *Registry, cond ast.Expr) (ast.Expr, *VocabType, bool) {
	bin, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL {
		return nil, nil, false
	}
	if isEmptyStringLit(bin.Y) {
		if vt, ok := unwrappedVocabExpr(pkg, reg, bin.X); ok {
			return unwrapStringCast(pkg, bin.X), vt, true
		}
	}
	if isEmptyStringLit(bin.X) {
		if vt, ok := unwrappedVocabExpr(pkg, reg, bin.Y); ok {
			return unwrapStringCast(pkg, bin.Y), vt, true
		}
	}
	return nil, nil, false
}

func unwrapStringCast(pkg *invariants.TypedPackage, expr ast.Expr) ast.Expr {
	expr = ast.Unparen(expr)
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return expr
	}
	if tv, ok := pkg.Info.Types[call.Fun]; ok && tv.IsType() {
		return ast.Unparen(call.Args[0])
	}
	return expr
}

func isEmptyStringLit(expr ast.Expr) bool {
	s, ok := invariants.LiteralString(ast.Unparen(expr))
	return ok && s == ""
}

func vocabMemberValue(pkg *invariants.TypedPackage, expr ast.Expr, vt *VocabType) (string, bool) {
	expr = ast.Unparen(expr)
	if tv, ok := pkg.Info.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		val := constant.StringVal(tv.Value)
		if _, exists := vt.Members[val]; exists {
			return val, true
		}
	}
	if s, _, ok := nonEmptyStringLit(pkg, expr); ok {
		if _, exists := vt.Members[s]; exists {
			return s, true
		}
	}
	return "", false
}

func defaultAssignsOrReturnsMember(pkg *invariants.TypedPackage, clause *ast.CaseClause, vt *VocabType) (string, token.Pos, bool) {
	var foundVal string
	var foundPos token.Pos
	for _, stmt := range clause.Body {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if foundVal != "" {
				return false
			}
			switch node := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				for _, res := range node.Results {
					if exprHasVocabType(pkg, res, vt) {
						if val, ok := vocabMemberValue(pkg, res, vt); ok {
							foundVal = val
							foundPos = res.Pos()
							return false
						}
					}
				}
			case *ast.AssignStmt:
				for i, rhs := range node.Rhs {
					if i >= len(node.Lhs) {
						break
					}
					if exprHasVocabType(pkg, node.Lhs[i], vt) || exprHasVocabType(pkg, rhs, vt) {
						if val, ok := vocabMemberValue(pkg, rhs, vt); ok {
							foundVal = val
							foundPos = rhs.Pos()
							return false
						}
					}
				}
			}
			return true
		})
		if foundVal != "" {
			return foundVal, foundPos, true
		}
	}
	return "", token.NoPos, false
}

func exprHasVocabType(pkg *invariants.TypedPackage, expr ast.Expr, vt *VocabType) bool {
	tv, ok := pkg.Info.Types[ast.Unparen(expr)]
	if !ok || tv.Type == nil {
		return false
	}
	t := types.Unalias(tv.Type)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	return types.Identical(t, vt.Named)
}

func stmtsAlwaysReturnError(prog *invariants.Program, pkg *invariants.TypedPackage, stmts []ast.Stmt) bool {
	for _, stmt := range stmts {
		if stmtAlwaysReturnsError(prog, pkg, stmt) {
			return true
		}
		if stmtMayExitWithoutRejecting(prog, pkg, stmt) {
			return false
		}
	}
	return false
}

func stmtMayExitWithoutRejecting(prog *invariants.Program, pkg *invariants.TypedPackage, stmt ast.Stmt) bool {
	if stmt == nil {
		return false
	}
	found := false
	ast.Inspect(stmt, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BranchStmt:
			found = true
			return false
		case *ast.ReturnStmt:
			if !returnsProvablyNonNilError(prog, pkg, node) {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func stmtAlwaysReturnsError(prog *invariants.Program, pkg *invariants.TypedPackage, stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return stmtsAlwaysReturnError(prog, pkg, s.List)
	case *ast.LabeledStmt:
		return stmtAlwaysReturnsError(prog, pkg, s.Stmt)
	case *ast.ReturnStmt:
		return returnsProvablyNonNilError(prog, pkg, s)
	case *ast.IfStmt:
		if s.Else == nil {
			return false
		}
		return stmtsAlwaysReturnError(prog, pkg, s.Body.List) && stmtAlwaysReturnsError(prog, pkg, s.Else)
	case *ast.SwitchStmt:
		return nestedSwitchAlwaysReturnsError(prog, pkg, s.Body)
	case *ast.TypeSwitchStmt:
		return nestedSwitchAlwaysReturnsError(prog, pkg, s.Body)
	}
	return false
}

func nestedSwitchAlwaysReturnsError(prog *invariants.Program, pkg *invariants.TypedPackage, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	hasDefault := false
	for _, raw := range body.List {
		clause, ok := raw.(*ast.CaseClause)
		if !ok {
			return false
		}
		if clause.List == nil {
			hasDefault = true
		}
		if !stmtsAlwaysReturnError(prog, pkg, clause.Body) {
			return false
		}
	}
	return hasDefault
}

var errorInterface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

func returnsProvablyNonNilError(prog *invariants.Program, pkg *invariants.TypedPackage, ret *ast.ReturnStmt) bool {
	for _, res := range ret.Results {
		if isProvablyNonNilErrorExpr(prog, pkg, res) {
			return true
		}
	}
	return false
}

func isProvablyNonNilErrorExpr(prog *invariants.Program, pkg *invariants.TypedPackage, expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	tv, ok := pkg.Info.Types[expr]
	if !ok || tv.Type == nil || !types.Implements(tv.Type, errorInterface) {
		return false
	}
	switch e := expr.(type) {
	case *ast.CallExpr:
		if fn, _ := typeutil.Callee(pkg.Info, e).(*types.Func); fn != nil && fn.Pkg() != nil {
			p, name := fn.Pkg().Path(), fn.Name()
			if (p == "errors" && name == "New") || (p == "fmt" && name == "Errorf") {
				return true
			}
		}
		return isNonNillableConcreteType(tv.Type)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			_, isLit := ast.Unparen(e.X).(*ast.CompositeLit)
			return isLit
		}
	case *ast.CompositeLit:
		return isNonNillableConcreteType(tv.Type)
	case *ast.Ident, *ast.SelectorExpr:
		if isNonNillableConcreteType(tv.Type) {
			return true
		}
		return isInitializedErrorSentinel(prog, pkg, e)
	}
	return false
}

func isNonNillableConcreteType(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Interface, *types.Pointer, *types.Slice, *types.Map, *types.Chan, *types.Signature:
		return false
	default:
		return true
	}
}

func isInitializedErrorSentinel(prog *invariants.Program, pkg *invariants.TypedPackage, expr ast.Expr) bool {
	var obj types.Object
	switch e := expr.(type) {
	case *ast.Ident:
		obj = pkg.Info.Uses[e]
	case *ast.SelectorExpr:
		obj = pkg.Info.Uses[e.Sel]
	}
	v, ok := obj.(*types.Var)
	if !ok || v.Pkg() == nil || v.Parent() != v.Pkg().Scope() {
		return false
	}
	targetPkg := prog.Packages[v.Pkg().Path()]
	if targetPkg == nil {
		return false
	}
	for _, file := range targetPkg.Syntax() {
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
					if targetPkg.Info.Defs[name] == v && i < len(vs.Values) {
						return isProvablyNonNilErrorExpr(prog, targetPkg, vs.Values[i])
					}
				}
			}
		}
	}
	return false
}

func sameExprTarget(pkg *invariants.TypedPackage, a, b ast.Expr) bool {
	a, b = ast.Unparen(a), ast.Unparen(b)
	switch lhs := a.(type) {
	case *ast.Ident:
		rhs, ok := b.(*ast.Ident)
		if !ok {
			return false
		}
		return pkg.Info.Uses[lhs] != nil && pkg.Info.Uses[lhs] == pkg.Info.Uses[rhs]
	case *ast.SelectorExpr:
		rhs, ok := b.(*ast.SelectorExpr)
		if !ok || lhs.Sel.Name != rhs.Sel.Name {
			return false
		}
		return sameExprTarget(pkg, lhs.X, rhs.X)
	}
	return false
}

func formatMissingPreview(missing []string) string {
	slices.Sort(missing)
	if len(missing) <= 3 {
		return strings.Join(missing, ", ")
	}
	return fmt.Sprintf("%s, +%d more", strings.Join(missing[:3], ", "), len(missing)-3)
}
