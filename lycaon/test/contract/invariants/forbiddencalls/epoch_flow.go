package forbiddencalls

import (
	"go/ast"
	"go/token"
	"go/types"
	"reflect"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// epochFlow follows worktree generations from repochange.Epoch and
// sourcesnapshot.ChangeToken through variables, fields, parameters and
// results. It does not follow a call through an interface or a value that
// was computed from a generation.
type epochFlow struct {
	generation types.Type
	carriers   map[types.Object]bool
	copies     []epochCopy
	columns    map[string][]types.Object
	columnOf   map[types.Object]string
}

// epochCopy is one assignment. index selects a result of a call with several.
type epochCopy struct {
	info  *types.Info
	to    types.Object
	from  ast.Expr
	index int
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
		for _, file := range pkg.Syntax() {
			flow.readFile(pkg.Info, file)
		}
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

func (g *epochFlow) copy(info *types.Info, to types.Object, from ast.Expr, index int) {
	if to == nil || to.Pkg() == nil || to.Name() == "_" || !strings.HasPrefix(to.Pkg().Path(), strings.TrimSuffix(internalPath, "internal/")) {
		return
	}
	g.copies = append(g.copies, epochCopy{info: info, to: to, from: from, index: index})
}

// assign pairs targets with values, or with the results of one call.
func (g *epochFlow) assign(info *types.Info, to []types.Object, from []ast.Expr) {
	for i, obj := range to {
		if len(from) == len(to) {
			g.copy(info, obj, from[i], 0)
		} else if len(from) == 1 {
			g.copy(info, obj, from[0], i)
		}
	}
}

func (g *epochFlow) readFile(info *types.Info, file *ast.File) {
	var results []*types.Tuple
	var stack []ast.Node
	ast.Inspect(file, func(n ast.Node) bool {
		if n == nil {
			switch stack[len(stack)-1].(type) {
			case *ast.FuncDecl, *ast.FuncLit:
				results = results[:len(results)-1]
			}
			stack = stack[:len(stack)-1]
			return true
		}
		stack = append(stack, n)
		switch node := n.(type) {
		case *ast.FuncDecl:
			results = append(results, resultsOf(info.TypeOf(node.Name)))
		case *ast.FuncLit:
			results = append(results, resultsOf(info.TypeOf(node)))
		case *ast.ReturnStmt:
			g.assign(info, tupleObjects(results[len(results)-1]), node.Results)
		case *ast.AssignStmt:
			if node.Tok == token.ASSIGN || node.Tok == token.DEFINE {
				to := make([]types.Object, len(node.Lhs))
				for i, lhs := range node.Lhs {
					to[i] = target(info, lhs)
				}
				g.assign(info, to, node.Rhs)
			}
		case *ast.ValueSpec:
			to := make([]types.Object, len(node.Names))
			for i, name := range node.Names {
				to[i] = info.Defs[name]
			}
			g.assign(info, to, node.Values)
		case *ast.CompositeLit:
			g.readLiteral(info, node)
		case *ast.CallExpr:
			if fn := calledFunc(info, node); fn != nil && !fn.Signature().Variadic() {
				g.assign(info, tupleObjects(fn.Signature().Params()), node.Args)
			}
		}
		return true
	})
}

func (g *epochFlow) readLiteral(info *types.Info, lit *ast.CompositeLit) {
	row, ok := pointee(info.TypeOf(lit)).Underlying().(*types.Struct)
	if !ok {
		return
	}
	for i, elt := range lit.Elts {
		if kv, keyed := elt.(*ast.KeyValueExpr); keyed {
			if key, ok := kv.Key.(*ast.Ident); ok {
				g.copy(info, origin(info.Uses[key]), kv.Value, 0)
			}
		} else if i < row.NumFields() {
			g.copy(info, origin(row.Field(i)), elt, 0)
		}
	}
}

func resultsOf(t types.Type) *types.Tuple {
	if sig, ok := t.(*types.Signature); ok {
		return sig.Results()
	}
	return nil
}

func tupleObjects(t *types.Tuple) []types.Object {
	out := make([]types.Object, t.Len())
	for i := range out {
		out[i] = t.At(i)
	}
	return out
}

func target(info *types.Info, expr ast.Expr) types.Object {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return info.ObjectOf(e)
	case *ast.SelectorExpr:
		return origin(info.ObjectOf(e.Sel))
	}
	return nil
}

func origin(obj types.Object) types.Object {
	if v, ok := obj.(*types.Var); ok {
		return v.Origin()
	}
	return obj
}

func calledFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		id = fun
	case *ast.SelectorExpr:
		id = fun.Sel
	default:
		return nil
	}
	fn, ok := info.Uses[id].(*types.Func)
	if !ok {
		return nil
	}
	return fn.Origin()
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

// compares reports an equality between generations or their fields. A
// different epoch type or a presence check cannot establish freshness.
func (g *epochFlow) compares(r *invariants.Run, info *types.Info, file *invariants.GoFile, expr *ast.BinaryExpr) bool {
	carries := false
	for _, operand := range []ast.Expr{expr.X, expr.Y} {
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
		carries = carries || g.carries(info, operand, 0)
	}
	return carries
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
	if result, seen := memo[pkg]; seen {
		return result
	}
	memo[pkg] = false
	for _, dep := range pkg.Imports() {
		if g.reaches(dep, memo) {
			memo[pkg] = true
			break
		}
	}
	return memo[pkg]
}
