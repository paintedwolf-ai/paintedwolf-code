package storedrecords

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/callgraph"
)

const (
	module     = "github.com/lycaon/lycaon"
	dbPackage  = module + "/internal/db"
	queriesDir = "lycaon/internal/db/queries"
	schemaDir  = "lycaon/internal/db"
)

// function is one production function with the values its variables take.
type function struct {
	obj    *types.Func
	rel    string
	info   *types.Info
	decl   *ast.FuncDecl
	params []*types.Var
	values map[types.Object][]ast.Expr
	calls  map[*ast.CallExpr][]*types.Func
}

type site struct {
	in   *function
	call *ast.CallExpr
}

type scanner struct {
	fset    *token.FileSet
	queries map[string]statement
	columns map[string]map[string]bool
	funcs   map[*types.Func]*function
	order   []*function
	callers map[*types.Func][]site
	// records are the types a table's rows are read into.
	records map[string]map[string]bool
	// loads are the functions that hand out a table's records.
	loads map[string]map[*types.Func]bool
	found map[string]string
}

func scan(r *invariants.Run) (map[string]string, int) {
	queries, err := statements(r.Tree(queriesDir, ".sql"))
	r.Must(err)
	var schema strings.Builder
	for _, file := range r.Tree(schemaDir, ".sql") {
		if file.Rel == schemaDir+"/schema.sql" {
			schema.WriteString(file.Text())
		}
	}
	columns, err := tableColumns(schema.String())
	r.Must(err)
	prog := callgraph.New(r.Types(), module)
	s := &scanner{
		fset: prog.Fset, queries: queries, columns: columns, funcs: map[*types.Func]*function{}, callers: map[*types.Func][]site{},
		records: map[string]map[string]bool{}, loads: map[string]map[*types.Func]bool{}, found: map[string]string{},
	}
	for _, pkg := range prog.Scanned {
		if pkg.Path == dbPackage || strings.HasPrefix(pkg.Path, module+"/internal/test") {
			continue
		}
		for i, file := range pkg.Syntax() {
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
					s.index(r, prog, pkg, pkg.Files[i], fn)
				}
			}
		}
	}
	s.findRecords()
	writes := 0
	for _, fn := range s.order {
		for call, targets := range fn.calls {
			for _, target := range targets {
				if st, ok := s.query(target); ok && st.table != "" {
					writes++
					if !st.guarded && !s.checkedBefore(fn, call, st.table) {
						s.checkWrite(fn, call, target.Name(), st)
					}
				}
			}
		}
	}
	return s.found, writes
}

func (s *scanner) index(r *invariants.Run, prog *callgraph.Program, pkg *invariants.TypedPackage, file *invariants.GoFile, decl *ast.FuncDecl) {
	obj, ok := pkg.Info.Defs[decl.Name].(*types.Func)
	if !ok {
		r.Fatalf("%s: %s has no function object", file.Rel, decl.Name.Name)
	}
	fn := &function{obj: obj, rel: file.Rel, info: pkg.Info, decl: decl, values: map[types.Object][]ast.Expr{}, calls: map[*ast.CallExpr][]*types.Func{}}
	for i := range obj.Signature().Params().Len() {
		fn.params = append(fn.params, obj.Signature().Params().At(i))
	}
	ast.Inspect(decl.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				rhs := n.Rhs[0]
				if len(n.Rhs) == len(n.Lhs) {
					rhs = n.Rhs[i]
				}
				fn.assign(lhs, rhs)
			}
		case *ast.ValueSpec:
			for i, name := range n.Names {
				if len(n.Values) == len(n.Names) {
					fn.assign(name, n.Values[i])
				} else if len(n.Values) == 1 {
					fn.assign(name, n.Values[0])
				}
			}
		case *ast.RangeStmt:
			if n.Value != nil {
				fn.assign(n.Value, n.X)
			}
		case *ast.CallExpr:
			targets := prog.Targets(r, file, pkg.Info, n)
			fn.calls[n] = targets
			for _, target := range targets {
				s.callers[target] = append(s.callers[target], site{fn, n})
			}
			// A decoder fills what an argument points to.
			for i, arg := range n.Args {
				if ref, ok := ast.Unparen(arg).(*ast.UnaryExpr); ok && ref.Op == token.AND {
					for j, other := range n.Args {
						if j != i {
							fn.assign(ref.X, other)
						}
					}
				}
			}
		}
		return true
	})
	s.funcs[obj] = fn
	s.order = append(s.order, fn)
}

func (fn *function) assign(to, value ast.Expr) {
	for {
		switch x := ast.Unparen(to).(type) {
		case *ast.SelectorExpr:
			to = x.X
		case *ast.IndexExpr:
			to = x.X
		case *ast.StarExpr:
			to = x.X
		case *ast.Ident:
			if obj := fn.object(x); obj != nil {
				fn.values[obj] = append(fn.values[obj], value)
			}
			return
		default:
			return
		}
	}
}

func (fn *function) object(id *ast.Ident) types.Object {
	if obj := fn.info.Defs[id]; obj != nil {
		return obj
	}
	return fn.info.Uses[id]
}

func (s *scanner) query(fn *types.Func) (statement, bool) {
	if fn.Pkg() == nil || fn.Pkg().Path() != dbPackage || !isNamed(receiver(fn), dbPackage, "Queries") {
		return statement{}, false
	}
	st, ok := s.queries[fn.Name()]
	return st, ok
}

func receiver(fn *types.Func) types.Type {
	if recv := fn.Signature().Recv(); recv != nil {
		return recv.Type()
	}
	return nil
}

func isNamed(typ types.Type, pkg, name string) bool {
	if typ == nil {
		return false
	}
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkg && named.Obj().Name() == name
}

func isTx(typ types.Type) bool      { return isNamed(typ, "database/sql", "Tx") }
func isQueries(typ types.Type) bool { return isNamed(typ, dbPackage, "Queries") }

// record names a struct or map type below its pointers and slices, or is empty.
func record(typ types.Type) string {
	if typ = recordType(typ); typ == nil {
		return ""
	}
	return types.TypeString(typ, nil)
}

func recordType(typ types.Type) types.Type {
	for {
		switch x := types.Unalias(typ).(type) {
		case *types.Pointer:
			typ = x.Elem()
		case *types.Slice:
			typ = x.Elem()
		case *types.Named:
			if _, ok := x.Underlying().(*types.Struct); ok && x.Obj().Pkg() != nil && strings.HasPrefix(x.Obj().Pkg().Path(), module) {
				return x
			}
			if _, ok := x.Underlying().(*types.Map); ok {
				return x
			}
			return nil
		case *types.Map:
			return x
		default:
			return nil
		}
	}
}

// findRecords names the types each table is read into: the row types of its
// queries and what the functions calling them return, then every function
// that hands such a record on.
func (s *scanner) findRecords() {
	add := func(table string, fn *types.Func) bool {
		if s.loads[table] == nil {
			s.loads[table], s.records[table] = map[*types.Func]bool{}, map[string]bool{}
		}
		if s.loads[table][fn] {
			return false
		}
		s.loads[table][fn] = true
		return true
	}
	results := func(fn *types.Func) []string {
		var out []string
		for i := range fn.Signature().Results().Len() {
			if typ := record(fn.Signature().Results().At(i).Type()); typ != "" {
				out = append(out, typ)
			}
		}
		return out
	}
	for _, fn := range s.order {
		for _, targets := range fn.calls {
			for _, target := range targets {
				st, _ := s.query(target)
				for _, table := range st.reads {
					if handedOut := results(fn.obj); len(handedOut) > 0 && add(table, fn.obj) {
						for _, typ := range handedOut {
							s.records[table][typ] = true
						}
					}
				}
			}
		}
	}
	for table := range s.loads {
		for changed := true; changed; {
			changed = false
			for _, fn := range s.order {
				if s.loads[table][fn.obj] {
					continue
				}
				handsOn := false
				for _, typ := range results(fn.obj) {
					handsOn = handsOn || s.records[table][typ]
				}
				if !handsOn {
					continue
				}
				for _, targets := range fn.calls {
					for _, target := range targets {
						if s.loads[table][target] && add(table, fn.obj) {
							changed = true
						}
					}
				}
			}
		}
	}
}

// carries reports a type that holds a record of the table, itself or in a field.
func (s *scanner) carries(table string, typ types.Type) bool {
	rec := recordType(typ)
	if rec == nil {
		return false
	}
	if s.records[table][record(rec)] {
		return true
	}
	st, ok := rec.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		if field := record(st.Field(i).Type()); field != "" && s.records[table][field] {
			return true
		}
	}
	return false
}

// A handle names the transaction a query runs in: the *sql.Tx value or the
// caller's transaction-bound Queries. Nil is no transaction.
type handle = types.Object

func (s *scanner) handleOf(fn *function, expr ast.Expr, seen map[types.Object]bool) handle {
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		obj := fn.object(x)
		if obj == nil || isTx(obj.Type()) {
			return obj
		}
		if !isQueries(obj.Type()) || seen[obj] {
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
			if isTx(fn.info.TypeOf(arg)) {
				return s.handleOf(fn, arg, seen)
			}
		}
	}
	return nil
}

// callHandle is the transaction a call is handed, as its receiver or argument.
func (s *scanner) callHandle(fn *function, call *ast.CallExpr) handle {
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && isQueries(fn.info.TypeOf(sel.X)) {
		return s.handleOf(fn, sel.X, map[types.Object]bool{})
	}
	for _, arg := range call.Args {
		if typ := fn.info.TypeOf(arg); isTx(typ) || isQueries(typ) {
			return s.handleOf(fn, arg, map[types.Object]bool{})
		}
	}
	return nil
}

// checkedBefore reports a guarded change of the same table that the
// transaction makes before call and whose outcome the function reads.
func (s *scanner) checkedBefore(fn *function, call *ast.CallExpr, table string) bool {
	tx := s.callHandle(fn, call)
	if tx == nil {
		return false
	}
	for earlier, targets := range fn.calls {
		if earlier.Pos() >= call.Pos() || s.callHandle(fn, earlier) != tx {
			continue
		}
		for _, target := range targets {
			if st, ok := s.query(target); ok && st.guarded && st.table == table && target.Signature().Results().Len() == 2 {
				return true
			}
		}
	}
	return false
}

type write struct {
	at    string
	query string
	st    statement
}

func (s *scanner) checkWrite(fn *function, call *ast.CallExpr, query string, st statement) {
	w := write{at: s.position(fn, call), query: query, st: st}
	for _, arg := range call.Args {
		arg = ast.Unparen(arg)
		if lit := fn.literal(arg); lit != nil {
			for _, elt := range lit.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if name, ok := kv.Key.(*ast.Ident); ok && st.writes(name.Name, s.columns[st.table]) {
						s.follow(w, fn, kv.Value, s.callHandle(fn, call), map[types.Object]bool{}, map[visit]bool{})
					}
				}
			}
			continue
		}
		s.follow(w, fn, arg, s.callHandle(fn, call), map[types.Object]bool{}, map[visit]bool{})
	}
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

type visit struct {
	param types.Object
	tx    handle
}

// follow walks a value back to the reads it comes from. tx is the
// transaction of the write as fn names it; nil when fn cannot be in it.
func (s *scanner) follow(w write, fn *function, expr ast.Expr, tx handle, seen map[types.Object]bool, lifted map[visit]bool) {
	next := func(expr ast.Expr) { s.follow(w, fn, expr, tx, seen, lifted) }
	switch x := ast.Unparen(expr).(type) {
	case *ast.Ident:
		obj := fn.object(x)
		if obj == nil || seen[obj] {
			return
		}
		seen[obj] = true
		for _, value := range fn.values[obj] {
			next(value)
		}
		for i, param := range fn.params {
			if param == obj && s.carries(w.st.table, param.Type()) {
				s.followCallers(w, fn, i, tx, lifted)
			}
		}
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
		if fn.info.Selections[x] != nil {
			next(x.X)
		}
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

func (s *scanner) followCall(w write, fn *function, call *ast.CallExpr, tx handle, next func(ast.Expr)) {
	for _, target := range fn.calls[call] {
		if st, ok := s.query(target); ok {
			if slices.Contains(st.reads, w.st.table) {
				s.judge(w, fn, call, target, tx)
			}
			return
		}
		if s.loads[w.st.table][target] {
			s.judge(w, fn, call, target, tx)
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

func (s *scanner) judge(w write, fn *function, call *ast.CallExpr, target *types.Func, tx handle) {
	read := s.callHandle(fn, call)
	if read != nil && read == tx {
		return
	}
	key := fn.rel + ":" + fn.decl.Name.Name + " " + w.query
	message := fmt.Sprintf("%s: %s reads %s through %s outside the transaction in which %s writes it back at %s; read and change the record in that transaction",
		key, s.position(fn, call), w.st.table, target.Name(), w.query, w.at)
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
		if txParam >= 0 && txParam < len(caller.call.Args) {
			outer = s.handleOf(caller.in, caller.call.Args[txParam], map[types.Object]bool{})
		}
		s.follow(w, caller.in, caller.call.Args[param], outer, map[types.Object]bool{}, lifted)
	}
}

func (s *scanner) position(fn *function, node ast.Node) string {
	return fmt.Sprintf("%s:%d", fn.rel, s.fset.Position(node.Pos()).Line)
}
