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
)

// checkVocabExhaustiveness reports switches over vocab-typed values that neither
// cover every member nor fail closed in default, default clauses that silently
// return or assign a member of the same vocab, and empty-value checks that
// silently assign a vocab member.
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
			scanFileExhaustiveness(r, reg, pkg, pkg.Syntax()[i])
		}
	}
	r.Expect(scanned, "non-generated Go files scanned for vocab exhaustiveness")
}

func scanFileExhaustiveness(r *invariants.Run, reg *Registry, pkg *invariants.TypedPackage, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.SwitchStmt:
			checkVocabSwitch(r, reg, pkg, node)
		case *ast.IfStmt:
			checkEmptyVocabDefault(r, reg, pkg, node)
		}
		return true
	})
}

func checkVocabSwitch(r *invariants.Run, reg *Registry, pkg *invariants.TypedPackage, stmt *ast.SwitchStmt) {
	if stmt.Tag == nil || stmt.Body == nil {
		return
	}
	vt, ok := unwrappedVocabExpr(pkg, reg, stmt.Tag)
	if !ok {
		return
	}
	covered := map[string]bool{}
	var defaultClause *ast.CaseClause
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
			if val, ok := vocabMemberValue(pkg, expr, vt); ok {
				covered[val] = true
			}
		}
	}

	if defaultClause != nil {
		if defaulted, pos, ok := defaultAssignsOrReturnsMember(pkg, defaultClause, vt); ok {
			r.ReportAt(pos, "switch default on %s silently defaults to vocab member %q", vt.Name, defaulted)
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
	if defaultClause != nil && clauseFailsClosed(pkg, defaultClause) {
		return
	}
	preview := formatMissingPreview(missing)
	if defaultClause == nil {
		r.ReportAt(stmt.Pos(), "switch on %s omits %d member(s) (%s) without a fail-closed default", vt.Name, len(missing), preview)
		return
	}
	r.ReportAt(defaultClause.Pos(), "switch on %s omits %d member(s) (%s) and default does not return an error, panic, or call assertNever", vt.Name, len(missing), preview)
}

func checkEmptyVocabDefault(r *invariants.Run, reg *Registry, pkg *invariants.TypedPackage, stmt *ast.IfStmt) {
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
				r.ReportAt(assign.Pos(), "empty check on %s silently defaults to vocab member %q", vt.Name, val)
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
	s, ok := invariants.StringLit(ast.Unparen(expr))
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
	t := tv.Type
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	return types.Identical(t, vt.Named)
}

func clauseFailsClosed(pkg *invariants.TypedPackage, clause *ast.CaseClause) bool {
	failsClosed := false
	for _, stmt := range clause.Body {
		ast.Inspect(stmt, func(n ast.Node) bool {
			if failsClosed {
				return false
			}
			switch node := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				if isPanicOrAssertNever(pkg, node) {
					failsClosed = true
					return false
				}
			case *ast.ReturnStmt:
				if returnsNonNilError(pkg, node) {
					failsClosed = true
					return false
				}
			}
			return true
		})
		if failsClosed {
			return true
		}
	}
	return false
}

func isPanicOrAssertNever(pkg *invariants.TypedPackage, call *ast.CallExpr) bool {
	fun := ast.Unparen(call.Fun)
	if id, ok := fun.(*ast.Ident); ok {
		if builtin, ok := pkg.Info.Uses[id].(*types.Builtin); ok && builtin.Name() == "panic" {
			return true
		}
		if strings.EqualFold(id.Name, "assertNever") {
			return true
		}
	}
	if fn := pkg.Callee(call); fn != nil && strings.EqualFold(fn.Name(), "assertNever") {
		return true
	}
	return false
}

var errorInterface = types.Universe.Lookup("error").Type().Underlying().(*types.Interface)

func returnsNonNilError(pkg *invariants.TypedPackage, ret *ast.ReturnStmt) bool {
	for _, res := range ret.Results {
		expr := ast.Unparen(res)
		if id, ok := expr.(*ast.Ident); ok && id.Name == "nil" {
			continue
		}
		tv, ok := pkg.Info.Types[expr]
		if !ok || tv.Type == nil {
			continue
		}
		if types.Implements(tv.Type, errorInterface) {
			return true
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
