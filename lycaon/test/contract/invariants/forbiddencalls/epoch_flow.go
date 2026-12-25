package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"reflect"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// epochFlow follows worktree generations from repochange.Epoch and
// sourcesnapshot.ChangeToken through variables, fields, parameters and
// results. It does not follow a call through an interface or a function value, a
// value computed from a generation, or a token through a map, a slice or a
// variadic argument.
type epochFlow struct {
	generation types.Type
	carriers   map[types.Object]bool
	copies     []valueCopy
	columns    map[string][]types.Object
	columnOf   map[types.Object]string
}

func newEpochFlow(r *invariants.Run, pkgs []*invariants.TypedPackage) *epochFlow {
	flow := &epochFlow{carriers: map[types.Object]bool{}, columns: map[string][]types.Object{}, columnOf: map[types.Object]string{}}
	for _, pkg := range pkgs {
		switch pkg.Path {
		case repochangePath:
			if epoch := pkg.Types.Scope().Lookup("Epoch"); epoch != nil {
				flow.generation = epoch.Type()
			}
		case internalPath + "sourcesnapshot":
			if token, ok := pkg.Types.Scope().Lookup("ChangeToken").(*types.Func); ok {
				flow.carriers[token.Signature().Results().At(0)] = true
			}
		case internalPath + "db":
			flow.readColumns(pkg.Types.Scope())
		}
		eachValueCopy(pkg, func(c valueCopy) {
			if !c.element {
				flow.copies = append(flow.copies, c)
			}
		})
	}
	if flow.generation == nil {
		r.Fatalf("repochange.Epoch is unavailable on this platform")
	}
	for changed := true; changed; {
		changed = false
		for _, c := range flow.copies {
			if !flow.carriers[c.to] && flow.carries(c.info, c.from, c.index) {
				flow.mark(c.to)
				changed = true
			}
		}
	}
	return flow
}

// readColumns joins the fields that hold one column, so a token written
// through query parameters is known again in the row that returns it.
func (g *epochFlow) readColumns(scope *types.Scope) {
	for _, name := range scope.Names() {
		row, ok := scope.Lookup(name).Type().Underlying().(*types.Struct)
		if !ok {
			continue
		}
		for i := range row.NumFields() {
			if column := reflect.StructTag(row.Tag(i)).Get("json"); column != "" {
				g.columns[column] = append(g.columns[column], row.Field(i))
				g.columnOf[row.Field(i)] = column
			}
		}
	}
}

func (g *epochFlow) mark(obj types.Object) {
	g.carriers[obj] = true
	for _, field := range g.columns[g.columnOf[obj]] {
		g.carriers[field] = true
	}
}

func (g *epochFlow) carries(info *types.Info, expr ast.Expr, index int) bool {
	expr = ast.Unparen(expr)
	if typ := info.TypeOf(expr); typ != nil && types.Identical(pointee(typ), g.generation) {
		return true
	}
	switch e := expr.(type) {
	case *ast.Ident:
		return g.carriers[info.ObjectOf(e)]
	case *ast.SelectorExpr:
		if g.carriers[origin(info.ObjectOf(e.Sel))] {
			return true
		}
		return info.Selections[e] != nil && g.carries(info, e.X, 0)
	case *ast.StarExpr:
		return g.carries(info, e.X, 0)
	case *ast.UnaryExpr:
		return e.Op == token.AND && g.carries(info, e.X, 0)
	case *ast.CallExpr:
		if info.Types[e.Fun].IsType() && len(e.Args) == 1 {
			return g.carries(info, e.Args[0], 0)
		}
		if fn := calledFunc(info, e); fn != nil && index < fn.Signature().Results().Len() {
			return g.carriers[fn.Signature().Results().At(index)]
		}
	}
	return false
}

// holds reports whether equal values of typ mean equal generations: it is one,
// or a struct, map, slice or array with one inside.
func (g *epochFlow) holds(typ types.Type, seen map[types.Type]bool) bool {
	typ = types.Unalias(typ)
	if types.Identical(typ, g.generation) {
		return true
	}
	if seen[typ] {
		return false
	}
	seen[typ] = true
	switch t := typ.Underlying().(type) {
	case *types.Struct:
		for field := range t.Fields() {
			if g.carriers[origin(field)] || g.holds(field.Type(), seen) {
				return true
			}
		}
	case *types.Map:
		return g.holds(t.Key(), seen) || g.holds(t.Elem(), seen)
	case *types.Slice:
		return g.holds(t.Elem(), seen)
	case *types.Array:
		return g.holds(t.Elem(), seen)
	}
	return false
}

// comparisonCalls compare their two arguments, or one with the elements of the
// other.
var comparisonCalls = map[string]bool{
	"maps.Equal": true, "slices.Equal": true, "reflect.DeepEqual": true, "slices.Contains": true, "slices.Index": true,
	"cmp.Compare": true,
}

// comparedPairs returns the operands that n compares: an operator, a switch
// over a value, or a call that isComparison accepts.
func comparedPairs(n ast.Node, isComparison func(*ast.CallExpr) bool) [][2]ast.Expr {
	var out [][2]ast.Expr
	switch node := n.(type) {
	case *ast.BinaryExpr:
		switch node.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			out = append(out, [2]ast.Expr{node.X, node.Y})
		}
	case *ast.SwitchStmt:
		if node.Tag == nil {
			break
		}
		for _, clause := range node.Body.List {
			for _, value := range clause.(*ast.CaseClause).List {
				out = append(out, [2]ast.Expr{node.Tag, value})
			}
		}
	case *ast.CallExpr:
		if len(node.Args) == 2 && isComparison(node) {
			out = append(out, [2]ast.Expr{node.Args[0], node.Args[1]})
		}
	}
	return out
}

func isComparisonCall(info *types.Info) func(*ast.CallExpr) bool {
	return func(call *ast.CallExpr) bool {
		fn := calledFunc(info, call)
		return fn != nil && comparisonCalls[fn.FullName()]
	}
}

// lookups returns the map indexes below body that read an entry.
func lookups(info *types.Info, body ast.Node) map[*ast.IndexExpr]bool {
	reads := map[*ast.IndexExpr]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		if index, ok := n.(*ast.IndexExpr); ok {
			reads[index] = isMap(info.TypeOf(index.X))
		}
		return true
	})
	ast.Inspect(body, func(n ast.Node) bool {
		if assign, ok := n.(*ast.AssignStmt); ok {
			for _, lhs := range assign.Lhs {
				if index, ok := ast.Unparen(lhs).(*ast.IndexExpr); ok {
					delete(reads, index)
				}
			}
		}
		return true
	})
	return reads
}

// compares reports a comparison between generations, their fields or values
// that hold them. A different epoch type, or a comparison with a constant, nil
// or an empty value, cannot establish freshness.
func (g *epochFlow) compares(r *invariants.Run, info *types.Info, file *invariants.GoFile, pair [2]ast.Expr) bool {
	found := false
	for _, operand := range pair {
		typ := info.TypeOf(operand)
		if typ == nil || typ == types.Typ[types.Invalid] {
			if file.Imports("C") {
				continue // a C value is never a worktree generation
			}
			r.Fatalf("%s: comparison operand has no resolved type", file.Site(operand.Pos()))
		}
		if info.Types[operand].Value != nil || typ == types.Typ[types.UntypedNil] {
			return false
		}
		if lit, ok := ast.Unparen(operand).(*ast.CompositeLit); ok && len(lit.Elts) == 0 {
			return false
		}
		found = found || g.carries(info, operand, 0) || g.holds(typ, map[types.Type]bool{})
	}
	return found
}

// reaches reports whether pkg declares a carrier or imports, at any depth, a
// package that does. No other package can hold a generation.
func (g *epochFlow) reaches(pkg *types.Package, memo map[*types.Package]bool) bool {
	if len(memo) == 0 {
		memo[g.generation.(*types.Named).Obj().Pkg()] = true
		for obj := range g.carriers {
			memo[obj.Pkg()] = true
		}
	}
	return dependsOn(pkg, memo)
}

// dependsOn reports whether memo holds pkg or a package that it imports at any
// depth, and remembers the answers in memo.
func dependsOn(pkg *types.Package, memo map[*types.Package]bool) bool {
	if result, seen := memo[pkg]; seen {
		return result
	}
	memo[pkg] = false
	for _, dep := range pkg.Imports() {
		if dependsOn(dep, memo) {
			memo[pkg] = true
			break
		}
	}
	return memo[pkg]
}
