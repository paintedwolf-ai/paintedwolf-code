package failclosed

import (
	"go/ast"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

const catalogViewDir = "internal/catalogview"

// ruleTypes names the types a permission, a refusal or a review is decided
// from. An empty value of one opens what its rules would have closed.
var ruleTypes = map[string][]string{
	"internal/settings":      {"ApprovalRule", "ApprovalRuleLayers"},
	"internal/extpacks":      {"ApprovalRuleUnit"},
	"internal/oar":           {"RuleSet"},
	"internal/detectionpack": {"Pack", "Catalog", "Matcher"},
	"internal/sandbox":       {"ToolProfile"},
	"internal/hostresources": {"PolicyEvaluator"},
}

// ruleScan judges one function body at a time, a function literal by itself.
type ruleScan struct {
	run   *invariants.Run
	pkg   *invariants.TypedPackage
	rules map[*types.TypeName]bool
	view  *types.TypeName
}

// Rules that cannot be read are never an empty set. A function that yields
// rules out of a call that can fail says so in its own result, no caller drops
// that error, and the rules of a catalog view are taken only where the view's
// unavailability is looked at.
func unreadRulesAreNeverAnEmptySet(r *invariants.Run) {
	scan := ruleScan{run: r, rules: map[*types.TypeName]bool{}}
	named := func(dir, name string) *types.TypeName {
		obj, ok := r.TypedPackage(dir).Types.Scope().Lookup(name).(*types.TypeName)
		if !ok {
			r.Fatalf("%s.%s is not a type", dir, name)
		}
		return obj
	}
	for dir, names := range ruleTypes {
		for _, name := range names {
			scan.rules[named(dir, name)] = true
		}
	}
	scan.view = named(catalogViewDir, "View")
	builders := 0
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		scan.pkg = pkg
		for i, file := range pkg.Syntax() {
			if ast.IsGenerated(file) {
				continue
			}
			for _, decl := range file.Decls {
				name := "init"
				if fn, ok := decl.(*ast.FuncDecl); ok {
					name = fn.Name.Name
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					switch fn := n.(type) {
					case *ast.FuncDecl:
						if obj, ok := pkg.Info.Defs[fn.Name].(*types.Func); ok && fn.Body != nil {
							builders += scan.judge(pkg.Files[i].Rel+":"+name, obj.Signature(), fn.Body)
						}
					case *ast.FuncLit:
						if sig, ok := pkg.Info.TypeOf(fn).(*types.Signature); ok {
							builders += scan.judge(pkg.Files[i].Rel+":"+name, sig, fn.Body)
						}
					}
					return true
				})
			}
		}
	}
	r.Expect(builders, "functions that yield rules out of a call that can fail")
}

// judge reports what one body does with rules it may not have read, and
// returns 1 when the function yields rules out of a call that can fail.
func (s ruleScan) judge(key string, sig *types.Signature, body *ast.BlockStmt) int {
	yields, answers, carries := false, false, false
	for v := range sig.Results().Variables() {
		yields = yields || s.isRules(v.Type())
		answers = answers || isError(v.Type())
		carries = carries || s.isView(v.Type())
	}
	var failing ast.Node
	var dropped []ast.Node
	taken := map[types.Object]ast.Node{}
	asked := map[types.Object]bool{}
	inspectOwn(body, func(n ast.Node) {
		switch node := n.(type) {
		case *ast.CallExpr:
			if failing == nil && s.canFail(node) {
				failing = node
			}
		case *ast.AssignStmt:
			if s.dropsError(node) {
				dropped = append(dropped, node)
			}
		case *ast.SelectorExpr:
			id, ok := ast.Unparen(node.X).(*ast.Ident)
			if !ok || !s.isView(s.pkg.Info.TypeOf(id)) {
				return
			}
			view := s.pkg.Info.ObjectOf(id)
			if node.Sel.Name == "Unavailable" {
				asked[view] = true
			} else if s.isRules(s.selected(node)) && taken[view] == nil {
				taken[view] = node
			}
		}
	})
	builds := 0
	if yields && failing != nil {
		builds = 1
		if !answers && !carries && !s.run.Exempt(key) {
			s.run.ReportAt(failing.Pos(), "%s yields rules, but its result cannot say that this read failed", key)
		}
	}
	for _, node := range dropped {
		if !s.run.Exempt(key) {
			s.run.ReportAt(node.Pos(), "%s drops the error of rules it could not read", key)
		}
	}
	for view, node := range taken {
		if fromCall(s.pkg, body, view) && !asked[view] && !carries && !s.run.Exempt(key) {
			s.run.ReportAt(node.Pos(), "%s takes rules of a catalog view without looking at Unavailable", key)
		}
	}
	return builds
}

// isRules reports a rule type, or a pointer to, list of or map to one.
func (s ruleScan) isRules(t types.Type) bool {
	for t != nil {
		switch shape := types.Unalias(t).(type) {
		case *types.Pointer:
			t = shape.Elem()
		case *types.Slice:
			t = shape.Elem()
		case *types.Map:
			t = shape.Elem()
		case *types.Named:
			return s.rules[shape.Obj()]
		default:
			return false
		}
	}
	return false
}

func (s ruleScan) isView(t types.Type) bool {
	if t == nil {
		return false
	}
	if ptr, ok := types.Unalias(t).(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj() == s.view
}

// selected is the type a selector takes: a field's own, or a method's result.
func (s ruleScan) selected(sel *ast.SelectorExpr) types.Type {
	t := s.pkg.Info.TypeOf(sel)
	if sig, ok := t.(*types.Signature); ok && sig.Results().Len() > 0 {
		return sig.Results().At(0).Type()
	}
	return t
}

// canFail reports a call that answers with an error or a catalog view.
func (s ruleScan) canFail(call *ast.CallExpr) bool {
	t := s.pkg.Info.TypeOf(call.Fun)
	if t == nil {
		return false
	}
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return false
	}
	if fn, ok := typeutil.Callee(s.pkg.Info, call).(*types.Func); ok && fn.Pkg() != nil && isErrorSource(fn.Pkg().Path()) {
		return false
	}
	for v := range sig.Results().Variables() {
		if isError(v.Type()) || s.isView(v.Type()) {
			return true
		}
	}
	return false
}

// isErrorSource reports packages whose calls return an error as their value.
func isErrorSource(path string) bool { return path == "errors" || path == "fmt" }

// dropsError reports an assignment that keeps rules and discards their error.
func (s ruleScan) dropsError(assign *ast.AssignStmt) bool {
	if len(assign.Rhs) != 1 || len(assign.Lhs) < 2 {
		return false
	}
	results, ok := s.pkg.Info.TypeOf(assign.Rhs[0]).(*types.Tuple)
	if !ok || results.Len() != len(assign.Lhs) {
		return false
	}
	rules, blank := false, false
	for i, lhs := range assign.Lhs {
		id, ok := lhs.(*ast.Ident)
		discarded := ok && id.Name == "_"
		rules = rules || s.isRules(results.At(i).Type()) && !discarded
		blank = blank || isError(results.At(i).Type()) && discarded
	}
	return rules && blank
}

func isError(t types.Type) bool {
	return types.Identical(t, types.Universe.Lookup("error").Type())
}

// inspectOwn visits body without the function literals inside it.
func inspectOwn(body *ast.BlockStmt, visit func(ast.Node)) {
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if n != nil {
			visit(n)
		}
		return true
	})
}

// fromCall reports a variable this body assigns from a call.
func fromCall(pkg *invariants.TypedPackage, body *ast.BlockStmt, v types.Object) bool {
	found := false
	inspectOwn(body, func(n ast.Node) {
		assign, ok := n.(*ast.AssignStmt)
		if !ok || assign.Tok != token.DEFINE && assign.Tok != token.ASSIGN {
			return
		}
		for i, lhs := range assign.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || pkg.Info.ObjectOf(id) != v {
				continue
			}
			rhs := assign.Rhs[0]
			if len(assign.Rhs) == len(assign.Lhs) {
				rhs = assign.Rhs[i]
			}
			if _, ok := ast.Unparen(rhs).(*ast.CallExpr); ok {
				found = true
			}
		}
	})
	return found
}
