package storedrecords

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"
)

// maxTexts bounds the forms of one statement that are read apart.
const maxTexts = 32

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

// texts lists the forms a statement's text can take, with a hole for every
// part known only at run time.
func (s *scanner) texts(fn *function, expr ast.Expr, seen map[types.Object]bool) []string {
	unknown := []string{string(rune(hole))}
	expr = ast.Unparen(expr)
	if value := fn.info.Types[expr].Value; value != nil && value.Kind() == constant.String {
		return []string{constant.StringVal(value)}
	}
	switch x := expr.(type) {
	case *ast.BinaryExpr:
		if x.Op == token.ADD {
			return join(s.texts(fn, x.X, seen), s.texts(fn, x.Y, seen))
		}
	case *ast.CompositeLit:
		var out []string
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			out = append(out, s.texts(fn, elt, seen)...)
		}
		return limited(out)
	case *ast.Ident:
		return s.variableTexts(fn, fn.object(x), seen)
	case *ast.CallExpr:
		return s.producedTexts(fn, x, seen)
	}
	return unknown
}

func (s *scanner) variableTexts(fn *function, obj types.Object, seen map[types.Object]bool) []string {
	unknown := []string{string(rune(hole))}
	if obj == nil || seen[obj] {
		return unknown
	}
	seen[obj] = true
	defer delete(seen, obj)
	var out []string
	for _, value := range fn.values[obj] {
		if !slices.Contains(fn.appended[obj], value) {
			out = append(out, s.texts(fn, value, seen)...)
		}
	}
	if i := slices.IndexFunc(fn.params, func(p *types.Var) bool { return types.Object(p) == obj }); i >= 0 {
		for _, caller := range s.callers[fn.obj] {
			if i < len(caller.call.Args) {
				out = append(out, s.texts(caller.in, caller.call.Args[i], seen)...)
			}
		}
		if len(out) == 0 {
			return unknown
		}
	}
	if len(out) == 0 {
		if len(fn.appended[obj]) == 0 {
			return unknown
		}
		out = []string{""}
	}
	for _, part := range fn.appended[obj] {
		out = join(out, s.texts(fn, part, seen))
	}
	return limited(out)
}

// producedTexts reads the calls that only pass text on, and the returns of the
// module's own functions.
func (s *scanner) producedTexts(fn *function, call *ast.CallExpr, seen map[types.Object]bool) []string {
	unknown := []string{string(rune(hole))}
	called := fn.calledMethod(call)
	if called == nil || called.Pkg() == nil {
		return unknown
	}
	name := called.Name()
	switch called.Pkg().Path() {
	case "strings":
		switch name {
		case "Repeat", "TrimSuffix", "TrimPrefix", "TrimSpace", "TrimRight", "Trim":
			return s.texts(fn, call.Args[0], seen)
		case "String":
			if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
				return s.texts(fn, sel.X, seen)
			}
		}
		return unknown
	case "fmt":
		if name == "Sprintf" {
			return s.formatted(fn, call, seen)
		}
		return unknown
	case dbPackage:
		if name == "INPlaceholders" {
			return []string{"?"}
		}
	}
	target := s.funcs[called.Origin()]
	if target == nil || seen[called.Origin()] {
		return unknown
	}
	seen[called.Origin()] = true
	defer delete(seen, called.Origin())
	var out []string
	for _, result := range target.returned {
		out = append(out, s.texts(target, result, seen)...)
	}
	if len(out) == 0 {
		return unknown
	}
	return limited(out)
}

// formatted fills the verbs of a constant format.
func (s *scanner) formatted(fn *function, call *ast.CallExpr, seen map[types.Object]bool) []string {
	format := s.texts(fn, call.Args[0], seen)
	if len(format) != 1 {
		return []string{string(rune(hole))}
	}
	out, argument := []string{""}, 1
	for rest := format[0]; ; {
		before, after, found := strings.Cut(rest, "%")
		out = join(out, []string{before})
		if !found {
			return out
		}
		if strings.HasPrefix(after, "%") {
			out = join(out, []string{"%"})
		} else {
			part := []string{string(rune(hole))}
			if argument < len(call.Args) && isString(fn.info.TypeOf(call.Args[argument])) {
				part = s.texts(fn, call.Args[argument], seen)
			}
			argument++
			out = join(out, part)
		}
		rest = after[min(1, len(after)):]
	}
}

func join(left, right []string) []string {
	var out []string
	for _, l := range left {
		for _, r := range right {
			out = append(out, l+r)
		}
	}
	return limited(out)
}

// limited gives up the texts it cannot read apart for one hole.
func limited(texts []string) []string {
	slices.Sort(texts)
	texts = slices.Compact(texts)
	if len(texts) > maxTexts {
		return []string{string(rune(hole))}
	}
	return texts
}
