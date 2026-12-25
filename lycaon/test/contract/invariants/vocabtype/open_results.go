package vocabtype

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// checkOpenResultGroup reports a decision that names one of the states in which a
// result waits to land. It asks the vocabulary's group instead, so that a result
// waiting for another reason is not left out. A decision is a comparison, a switch
// case that parts the states, a list that holds some of them, a lookup by one, and
// one passed on untyped, as query arguments are. Writing a state is none.
func checkOpenResultGroup(r *invariants.Run) {
	reg := Discover(r)
	vt, ok := reg.ByKey[r.TypedPackage("pkg/api").Path+".WorkerMergeStatus"]
	if !ok {
		r.Fatalf("pkg/api declares no WorkerMergeStatus")
	}
	c := openResultCheck{r: r, reg: reg, vt: vt, open: invariants.Unclaimed(r)}
	prog := r.Types()
	scanned := 0
	for _, pkgPath := range prog.Order {
		pkg := prog.Packages[pkgPath]
		if pkg == nil || pkg.Info == nil {
			continue
		}
		for i, f := range pkg.Files {
			if isGeneratedGoFile(f.Rel) || !invariants.Production(f) {
				continue
			}
			scanned++
			c.scan(pkg, f, pkg.Syntax()[i])
		}
	}
	r.Expect(scanned, "production Go files scanned for decisions on open results")
}

type openResultCheck struct {
	r    *invariants.Run
	reg  *Registry
	vt   *VocabType
	open map[string]bool
}

func (c openResultCheck) scan(pkg *invariants.TypedPackage, f *invariants.GoFile, file *ast.File) {
	report := func(pos token.Pos, value, how string) {
		c.r.ReportKey(f.Site(pos), pos, "%s the open state %q alone; ask for the group with IsUnclaimed or IsInFlight", how, value)
	}
	one := func(expr ast.Expr, how string) {
		if value, ok := c.state(pkg, expr); ok {
			report(expr.Pos(), value, how)
		}
	}
	some := func(exprs []ast.Expr, how string) {
		held, first := map[string]bool{}, ast.Expr(nil)
		for _, expr := range exprs {
			if value, ok := c.state(pkg, expr); ok {
				held[value] = true
				if first == nil {
					first = expr
				}
			}
		}
		if len(held) > 0 && len(held) < len(c.open) {
			one(first, how)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.EQL || node.Op == token.NEQ {
				one(node.X, "compares with")
				one(node.Y, "compares with")
			}
		case *ast.CaseClause:
			some(node.List, "has a case for")
		case *ast.IndexExpr:
			one(node.Index, "looks up")
		case *ast.CompositeLit:
			if tv, ok := pkg.Info.Types[node]; ok && listsStates(tv.Type) {
				some(node.Elts, "lists")
			}
		case *ast.CallExpr:
			for i, arg := range node.Args {
				if passedUntyped(pkg, node, i) {
					one(arg, "passes on")
				}
			}
		}
		return true
	})
}

// state is the open state that expr names, also through a conversion to string.
// Other vocabularies use the same words, so the type decides.
func (c openResultCheck) state(pkg *invariants.TypedPackage, expr ast.Expr) (string, bool) {
	expr = ast.Unparen(expr)
	tv := pkg.Info.Types[expr]
	if tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	if vt, ok := unwrappedVocabExpr(pkg, c.reg, expr); !ok || vt != c.vt {
		return "", false
	}
	value := constant.StringVal(tv.Value)
	return value, c.open[value]
}

// listsStates reports a slice or an array.
func listsStates(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Slice, *types.Array:
		return true
	}
	return false
}

// passedUntyped reports an argument whose parameter is an interface, so that only
// its text says what it is.
func passedUntyped(pkg *invariants.TypedPackage, call *ast.CallExpr, i int) bool {
	tv, ok := pkg.Info.Types[call.Fun]
	if !ok || tv.IsType() || call.Ellipsis.IsValid() && i == len(call.Args)-1 {
		return false
	}
	if tv.IsBuiltin() {
		// Of the built-in functions, only append passes a value on.
		result := pkg.Info.Types[call].Type
		if i == 0 || result == nil {
			return false
		}
		list, ok := result.Underlying().(*types.Slice)
		return ok && types.IsInterface(list.Elem())
	}
	sig, ok := tv.Type.Underlying().(*types.Signature)
	if !ok {
		return false
	}
	params := sig.Params()
	if last := params.Len() - 1; sig.Variadic() && i >= last {
		list, ok := params.At(last).Type().Underlying().(*types.Slice)
		return ok && types.IsInterface(list.Elem())
	}
	return i < params.Len() && types.IsInterface(params.At(i).Type())
}
