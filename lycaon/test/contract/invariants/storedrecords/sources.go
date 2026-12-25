package storedrecords

import (
	"go/ast"
	"go/types"
	"slices"
)

// executed is one statement a call runs, with the values bound to it.
type executed struct {
	name string
	statement
	// arguments are the bound values; spread marks a last one that is a slice.
	arguments []ast.Expr
	spread    bool
	// call is the one that names the transaction: the preparing call of a
	// prepared statement.
	call *ast.CallExpr
}

// door is a function that runs the statement it is handed.
type door struct {
	text int
	// values is the index of the first bound value, or -1.
	values int
}

// databaseDoor reads the methods that database/sql and the stores around it
// run statements with, from their name and signature.
func databaseDoor(fn *types.Func) (door, bool) {
	sig := fn.Signature()
	if sig.Recv() == nil || sig.Params().Len() < 2 || !isString(sig.Params().At(1).Type()) || !isNamed(sig.Params().At(0).Type(), "context", "Context") {
		return door{}, false
	}
	switch fn.Name() {
	case "ExecContext", "QueryContext", "QueryRowContext":
		return door{text: 1, values: 2}, sig.Variadic()
	case "PrepareContext":
		return door{text: 1, values: -1}, sig.Params().Len() == 2
	}
	return door{}, false
}

func isString(typ types.Type) bool {
	basic, ok := typ.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.String
}

func isPreparedStatement(typ types.Type) bool { return isNamed(typ, "database/sql", "Stmt") }

// isExecutor reports an interface that runs statements and cannot begin a
// transaction, so that the caller chooses what they run in.
func isExecutor(typ types.Type) bool {
	if typ == nil {
		return false
	}
	iface, ok := typ.Underlying().(*types.Interface)
	if !ok {
		return false
	}
	runs := false
	for i := range iface.NumMethods() {
		switch iface.Method(i).Name() {
		case "ExecContext", "QueryContext", "QueryRowContext":
			runs = true
		case "BeginTx":
			return false
		}
	}
	return runs
}

// calledMethod is the method or function a call names, before an interface is
// resolved to its implementations.
func (fn *function) calledMethod(call *ast.CallExpr) *types.Func {
	var obj types.Object
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		obj = fn.info.Uses[fun]
	case *ast.SelectorExpr:
		obj = fn.info.Uses[fun.Sel]
	}
	called, _ := obj.(*types.Func)
	return called
}

func (s *scanner) doorOf(fn *function, call *ast.CallExpr) (door, bool) {
	called := fn.calledMethod(call)
	if called == nil {
		return door{}, false
	}
	if d, ok := databaseDoor(called); ok {
		return d, true
	}
	d, ok := s.doors[called.Origin()]
	return d, ok
}

// findDoors names the functions that pass a parameter on as the statement.
func (s *scanner) findDoors() {
	for changed := true; changed; {
		changed = false
		for _, fn := range s.order {
			if _, known := s.doors[fn.obj]; known {
				continue
			}
			for call := range fn.calls {
				d, ok := s.doorOf(fn, call)
				if !ok || d.text >= len(call.Args) {
					continue
				}
				text := fn.parameter(call.Args[d.text])
				if text < 0 {
					continue
				}
				values := -1
				if d.values >= 0 && d.values < len(call.Args) {
					values = fn.parameter(call.Args[d.values])
				}
				s.doors[fn.obj] = door{text: text, values: values}
				changed = true
				break
			}
		}
	}
}

// parameter is the index of the parameter that expr names, or -1.
func (fn *function) parameter(expr ast.Expr) int {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || len(fn.values[fn.object(id)]) > 0 {
		return -1
	}
	return slices.IndexFunc(fn.params, func(p *types.Var) bool { return types.Object(p) == fn.object(id) })
}

// executes lists the statements a call runs: the generated query, or the text
// it hands to the database. A door is judged at its callers.
func (s *scanner) executes(fn *function, call *ast.CallExpr) []executed {
	if known, ok := s.runs[call]; ok {
		return known
	}
	var out []executed
	for _, target := range fn.calls[call] {
		if st, ok := s.query(target); ok {
			out = append(out, executed{name: target.Name(), statement: st, call: call})
		}
	}
	if len(out) == 0 {
		out = s.written(fn, call)
	}
	s.runs[call] = out
	return out
}

func (s *scanner) written(fn *function, call *ast.CallExpr) []executed {
	preparing, values := call, -1
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && isPreparedStatement(fn.info.TypeOf(sel.X)) {
		if sel.Sel.Name == "Close" {
			return nil
		}
		if preparing = fn.producer(sel.X); preparing == nil {
			return nil
		}
		values = 1
	}
	d, ok := s.doorOf(fn, preparing)
	if !ok || d.text >= len(preparing.Args) || values < 0 && isPreparedStatement(firstResult(fn.info.TypeOf(call))) {
		return nil
	}
	if fn.parameter(preparing.Args[d.text]) >= 0 {
		return nil
	}
	if values < 0 {
		values = d.values
	}
	var out []executed
	for _, text := range s.texts(fn, preparing.Args[d.text], map[types.Object]bool{}) {
		for _, st := range parse(text) {
			run := executed{name: st.title(), statement: st, call: preparing, spread: call.Ellipsis.IsValid()}
			if values >= 0 && values < len(call.Args) {
				run.arguments = call.Args[values:]
			}
			out = append(out, run)
		}
	}
	return out
}

func firstResult(typ types.Type) types.Type {
	if tuple, ok := typ.(*types.Tuple); ok && tuple.Len() > 0 {
		return tuple.At(0).Type()
	}
	return typ
}

// producer is the call whose result expr holds.
func (fn *function) producer(expr ast.Expr) *ast.CallExpr {
	expr = ast.Unparen(expr)
	if call, ok := expr.(*ast.CallExpr); ok {
		return call
	}
	if id, ok := expr.(*ast.Ident); ok {
		for _, value := range fn.values[fn.object(id)] {
			if call, ok := ast.Unparen(value).(*ast.CallExpr); ok {
				return call
			}
		}
	}
	return nil
}

func (st statement) title() string {
	switch {
	case st.unread && st.table == "":
		return "statement put together at run time"
	case st.table != "":
		return "statement on " + st.table
	}
	return "statement"
}
