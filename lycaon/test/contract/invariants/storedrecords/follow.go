package storedrecords

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
)

// A handle names the transaction a statement runs in: the *sql.Tx value, or
// the Queries or executor that the caller binds to one. Nil is no transaction.
type handle = types.Object

func (s *scanner) handleOf(fn *function, expr ast.Expr, seen map[types.Object]bool) handle {
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		obj := fn.object(x)
		if obj == nil || isTx(obj.Type()) {
			return obj
		}
		if !isQueries(obj.Type()) && !isExecutor(obj.Type()) || seen[obj] {
			return nil
		}
		seen[obj] = true
		values := fn.values[obj]
		if len(values) == 0 {
			return obj
		}
		for _, value := range values {
			if h := s.handleOf(fn, value, seen); h != nil {
				return h
			}
		}
	case *ast.SelectorExpr:
		if obj := fn.info.Uses[x.Sel]; obj != nil && isTx(obj.Type()) {
			return obj
		}
	case *ast.CallExpr:
		for _, arg := range x.Args {
			if bindsTransaction(fn.info.TypeOf(arg)) {
				return s.handleOf(fn, arg, seen)
			}
		}
	}
	return nil
}

func bindsTransaction(typ types.Type) bool { return isTx(typ) || isQueries(typ) || isExecutor(typ) }

// callHandle is the transaction a call is handed, as its receiver or argument.
func (s *scanner) callHandle(fn *function, call *ast.CallExpr) handle {
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && bindsTransaction(fn.info.TypeOf(sel.X)) {
		return s.handleOf(fn, sel.X, map[types.Object]bool{})
	}
	for _, arg := range call.Args {
		if bindsTransaction(fn.info.TypeOf(arg)) {
			return s.handleOf(fn, arg, map[types.Object]bool{})
		}
	}
	return nil
}

// checkedBefore reports a guarded change of the same table that the
// transaction makes before call and whose outcome the function reads.
func (s *scanner) checkedBefore(fn *function, call *ast.CallExpr, run executed) bool {
	tx := s.callHandle(fn, run.call)
	if tx == nil {
		return false
	}
	for earlier := range fn.calls {
		if earlier.Pos() >= call.Pos() {
			continue
		}
		for _, other := range s.executes(fn, earlier) {
			if other.table == run.table && s.callHandle(fn, other.call) == tx && s.refusesChanged(fn, earlier, other) {
				return true
			}
		}
	}
	return false
}

// refusesChanged reports a guarded rewrite whose outcome is read, so that a row
// another transaction changed first is neither overwritten nor passed over.
func (s *scanner) refusesChanged(fn *function, call *ast.CallExpr, run executed) bool {
	return run.guarded && s.outcomeRead(fn, call, run.returning, map[*types.Func]bool{})
}

// outcomeRead reports that the count of changed rows, or the rows themselves,
// reach a variable here or in every caller.
func (s *scanner) outcomeRead(fn *function, call *ast.CallExpr, returning bool, seen map[*types.Func]bool) bool {
	if returning {
		return true
	}
	results, ok := fn.info.TypeOf(call).(*types.Tuple)
	if !ok || results.Len() < 2 {
		return false
	}
	if to := fn.bound[call]; len(to) > 0 {
		id, ok := to[0].(*ast.Ident)
		return !ok || id.Name != "_"
	}
	if !slices.Contains(fn.returned, ast.Expr(call)) || seen[fn.obj] {
		return false
	}
	seen[fn.obj] = true
	for _, caller := range s.callers[fn.obj] {
		if !s.outcomeRead(caller.in, caller.call, false, seen) {
			return false
		}
	}
	return true
}

type write struct {
	at    string
	query string
	st    statement
}

func (s *scanner) checkWrite(fn *function, call *ast.CallExpr, run executed) {
	w := write{at: s.position(fn, call), query: run.name, st: run.statement}
	tx := s.callHandle(fn, run.call)
	if run.arguments != nil {
		for i, arg := range run.arguments {
			// The place of a value in a slice is known only at run time.
			spread := run.spread && i == len(run.arguments)-1
			if spread || i < len(run.parameters) && run.parameters[i].written {
				s.follow(w, fn, ast.Unparen(arg), tx, map[place]bool{}, map[visit]bool{})
			}
		}
		return
	}
	for _, arg := range call.Args {
		arg = ast.Unparen(arg)
		if lit := fn.literal(arg); lit != nil {
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if name, ok := kv.Key.(*ast.Ident); ok && run.writes(name.Name, s.columns[run.table]) {
						s.follow(w, fn, kv.Value, tx, map[place]bool{}, map[visit]bool{})
					}
				}
			}
			continue
		}
		s.follow(w, fn, arg, tx, map[place]bool{}, map[visit]bool{})
	}
}

// reportUnread names a rewrite whose text exists only at run time, where no
// reader can tell what it changes.
func (s *scanner) reportUnread(fn *function, call *ast.CallExpr, run executed) {
	key := fn.rel + ":" + fn.decl.Name.Name + " " + run.name
	s.report(key, fmt.Sprintf("%s: %s runs a statement put together at run time; name its tables and columns in constants, or in one list built from the schema", key, s.position(fn, call)))
}

// literal is the composite value of expr, also through one variable.
func (fn *function) literal(expr ast.Expr) *ast.CompositeLit {
	if ref, ok := expr.(*ast.UnaryExpr); ok && ref.Op == token.AND {
		expr = ref.X
	}
	if id, ok := expr.(*ast.Ident); ok {
		if values := fn.values[fn.object(id)]; len(values) == 1 {
			expr = ast.Unparen(values[0])
		}
	}
	lit, _ := expr.(*ast.CompositeLit)
	return lit
}

// place is a variable or one field of it.
type place struct {
	variable types.Object
	field    string
}

type visit struct {
	param types.Object
	tx    handle
}

// follow walks a value back to the reads it comes from. tx is the
// transaction of the write as fn names it; nil when fn cannot be in it.
func (s *scanner) follow(w write, fn *function, expr ast.Expr, tx handle, seen map[place]bool, lifted map[visit]bool) {
	next := func(expr ast.Expr) { s.follow(w, fn, expr, tx, seen, lifted) }
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		s.followVariable(w, fn, x, "", tx, seen, lifted)
	case *ast.SelectorExpr:
		if w.st.leaves(x.Sel.Name, s.columns[w.st.table]) {
			return
		}
		if lit := fn.literal(ast.Unparen(x.X)); lit != nil {
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if name, ok := kv.Key.(*ast.Ident); ok && name.Name == x.Sel.Name {
						next(kv.Value)
					}
				}
			}
			return
		}
		if fn.info.Selections[x] == nil {
			return
		}
		if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
			s.followVariable(w, fn, id, x.Sel.Name, tx, seen, lifted)
			return
		}
		next(x.X)
	case *ast.CallExpr:
		s.followCall(w, fn, x, tx, next)
	case *ast.CompositeLit:
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			next(elt)
		}
	case *ast.UnaryExpr:
		next(x.X)
	case *ast.StarExpr:
		next(x.X)
	case *ast.IndexExpr:
		next(x.X)
	case *ast.SliceExpr:
		next(x.X)
	case *ast.TypeAssertExpr:
		next(x.X)
	case *ast.BinaryExpr:
		switch x.Op {
		case token.ADD, token.SUB, token.MUL, token.QUO, token.OR, token.AND:
			next(x.X)
			next(x.Y)
		}
	}
}

// followVariable walks a variable, or one field of it, back to the values it
// takes, the columns read into it, and the callers that hand it in.
func (s *scanner) followVariable(w write, fn *function, id *ast.Ident, field string, tx handle, seen map[place]bool, lifted map[visit]bool) {
	obj := fn.object(id)
	at := place{obj, field}
	if obj == nil || seen[at] {
		return
	}
	seen[at] = true
	for _, value := range fn.values[obj] {
		s.follow(w, fn, value, tx, seen, lifted)
	}
	for _, from := range fn.scanned[obj] {
		if field != "" && from.field != "" && from.field != field {
			continue
		}
		if column := s.columnRead(fn, from); column != "" && w.st.leaves(column, s.columns[w.st.table]) {
			continue
		}
		s.follow(w, fn, from.row, tx, seen, lifted)
	}
	for i, param := range fn.params {
		if types.Object(param) == obj && (s.carries(w.st.table, param.Type()) || isRow(param.Type())) {
			s.followCallers(w, fn, i, tx, lifted)
		}
	}
}

// isRow reports a value whose columns are read with Scan.
func isRow(typ types.Type) bool {
	if isNamed(typ, "database/sql", "Row") || isNamed(typ, "database/sql", "Rows") {
		return true
	}
	iface, ok := typ.Underlying().(*types.Interface)
	return ok && iface.NumMethods() == 1 && iface.Method(0).Name() == "Scan"
}

// columnRead is the column a Scan position holds, where the statement that
// made the row is in sight.
func (s *scanner) columnRead(fn *function, from scanned) string {
	call := fn.producer(from.row)
	if call == nil {
		return ""
	}
	runs := s.executes(fn, call)
	if len(runs) != 1 || from.column >= len(runs[0].columns) {
		return ""
	}
	return runs[0].columns[from.column]
}

func (s *scanner) followCall(w write, fn *function, call *ast.CallExpr, tx handle, next func(ast.Expr)) {
	if runs := s.executes(fn, call); len(runs) > 0 {
		for _, run := range runs {
			if slices.Contains(run.reads, w.st.table) {
				s.judge(w, fn, run.call, run.name, tx)
			}
		}
		return
	}
	for _, target := range fn.calls[call] {
		if s.loads[w.st.table][target] {
			s.judge(w, fn, call, target.Name(), tx)
			return
		}
	}
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && fn.info.Selections[sel] != nil {
		next(sel.X)
	}
	for _, arg := range call.Args {
		next(arg)
	}
}

func (s *scanner) judge(w write, fn *function, call *ast.CallExpr, reader string, tx handle) {
	read := s.callHandle(fn, call)
	if read == nil {
		read = s.heldBy(fn, call, w.st.table)
	}
	if read != nil && read == tx {
		return
	}
	key := fn.rel + ":" + fn.decl.Name.Name + " " + w.query
	message := fmt.Sprintf("%s: %s reads %s through %s outside the transaction in which %s writes it back at %s; read and change the record in that transaction",
		key, s.position(fn, call), w.st.table, reader, w.query, w.at)
	s.report(key, message)
}

// heldBy is the transaction in a field that every read of the table by the
// called method runs in.
func (s *scanner) heldBy(fn *function, call *ast.CallExpr, table string) handle {
	var held handle
	for _, target := range fn.calls[call] {
		in := s.funcs[target]
		if in == nil {
			continue
		}
		for inner := range in.calls {
			for _, run := range s.executes(in, inner) {
				if !slices.Contains(run.reads, table) {
					continue
				}
				tx := s.callHandle(in, run.call)
				if !isField(tx) || held != nil && held != tx {
					return nil
				}
				held = tx
			}
		}
	}
	return held
}

func isField(obj types.Object) bool {
	v, ok := obj.(*types.Var)
	return ok && v.IsField()
}

func (s *scanner) report(key, message string) {
	if known, ok := s.found[key]; !ok || message < known {
		s.found[key] = message
	}
}

// followCallers continues at every call that hands fn the record.
func (s *scanner) followCallers(w write, fn *function, param int, tx handle, lifted map[visit]bool) {
	at := visit{fn.params[param], tx}
	if lifted[at] {
		return
	}
	lifted[at] = true
	txParam := -1
	for i, p := range fn.params {
		if tx != nil && types.Object(p) == tx {
			txParam = i
		}
	}
	for _, caller := range s.callers[fn.obj] {
		if param >= len(caller.call.Args) {
			continue
		}
		var outer handle
		if isField(tx) {
			outer = tx
		}
		if txParam >= 0 && txParam < len(caller.call.Args) {
			outer = s.handleOf(caller.in, caller.call.Args[txParam], map[types.Object]bool{})
		}
		s.follow(w, caller.in, caller.call.Args[param], outer, map[place]bool{}, lifted)
	}
}

func (s *scanner) position(fn *function, node ast.Node) string {
	return fmt.Sprintf("%s:%d", fn.rel, s.fset.Position(node.Pos()).Line)
}
