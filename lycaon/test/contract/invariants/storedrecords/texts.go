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
const maxTexts = 128

// global is a package-level variable: the text embedded into it, or its
// initial value.
type global struct {
	embedded *string
	in       *function
	value    ast.Expr
}

// origin is an expression a value comes from, in the function that holds it.
type origin struct {
	in   *function
	expr ast.Expr
}

func unknownText() []string { return []string{string(rune(hole))} }

// origins are the values a variable takes, or none if one is out of sight.
func (s *scanner) origins(fn *function, obj types.Object) []origin {
	if g, ok := s.globals[obj]; ok {
		if g.value == nil || s.reassigned[obj] {
			return nil
		}
		return []origin{{g.in, g.value}}
	}
	var out []origin
	for _, value := range fn.values[obj] {
		if !slices.Contains(fn.appended[obj], value) {
			out = append(out, origin{fn, value})
		}
	}
	if i := slices.IndexFunc(fn.params, func(p *types.Var) bool { return types.Object(p) == obj }); i >= 0 {
		for _, caller := range s.callers[fn.obj] {
			if i < len(caller.call.Args) {
				out = append(out, origin{caller.in, caller.call.Args[i]})
			}
		}
	}
	return out
}

// texts lists the forms a statement's text can take, with a hole for every
// part known only at run time. A list of texts has the forms of its elements.
func (s *scanner) texts(fn *function, expr ast.Expr, seen map[types.Object]bool) []string {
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
	case *ast.SelectorExpr:
		if fn.info.Selections[x] == nil {
			return s.variableTexts(fn, fn.info.Uses[x.Sel], seen)
		}
		return s.fieldTexts(fn, x, seen)
	case *ast.CallExpr:
		return s.producedTexts(fn, x, seen)
	}
	return unknownText()
}

func (s *scanner) variableTexts(fn *function, obj types.Object, seen map[types.Object]bool) []string {
	if obj == nil || seen[obj] {
		return unknownText()
	}
	if g, ok := s.globals[obj]; ok && g.embedded != nil && !s.reassigned[obj] {
		return []string{*g.embedded}
	}
	seen[obj] = true
	defer delete(seen, obj)
	var out []string
	for _, from := range s.origins(fn, obj) {
		out = append(out, s.texts(from.in, from.expr, seen)...)
	}
	if len(out) == 0 {
		if len(fn.appended[obj]) == 0 {
			return unknownText()
		}
		out = []string{""}
	}
	for _, part := range fn.appended[obj] {
		out = join(out, s.texts(fn, part, seen))
	}
	return limited(out)
}

// fieldTexts reads a field of the literals that its struct is taken from.
func (s *scanner) fieldTexts(fn *function, sel *ast.SelectorExpr, seen map[types.Object]bool) []string {
	literals, ok := s.literals(fn, sel.X, seen)
	if !ok || len(literals) == 0 {
		return unknownText()
	}
	var out []string
	for _, from := range literals {
		value := fieldValue(from.in.info, from.expr.(*ast.CompositeLit), sel.Sel.Name)
		if value == nil {
			out = append(out, "")
			continue
		}
		out = append(out, s.texts(from.in, value, seen)...)
	}
	return limited(out)
}

// literals are the struct literals an expression takes its value from; false
// means that one is out of sight.
func (s *scanner) literals(fn *function, expr ast.Expr, seen map[types.Object]bool) ([]origin, bool) {
	var parts []origin
	switch x := ast.Unparen(expr).(type) {
	case *ast.CompositeLit:
		if structOf(fn.info.TypeOf(x)) != nil {
			return []origin{{fn, x}}, true
		}
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			parts = append(parts, origin{fn, elt})
		}
	case *ast.UnaryExpr:
		if x.Op != token.AND {
			return nil, false
		}
		parts = []origin{{fn, x.X}}
	case *ast.IndexExpr:
		parts = []origin{{fn, x.X}}
	case *ast.Ident:
		obj := fn.object(x)
		if obj == nil || seen[obj] {
			return nil, false
		}
		seen[obj] = true
		defer delete(seen, obj)
		if parts = s.origins(fn, obj); len(parts) == 0 {
			return nil, false
		}
	default:
		return nil, false
	}
	var out []origin
	for _, part := range parts {
		found, ok := s.literals(part.in, part.expr, seen)
		if !ok {
			return nil, false
		}
		out = append(out, found...)
	}
	return out, true
}

func structOf(typ types.Type) *types.Struct {
	if typ == nil {
		return nil
	}
	if ptr, ok := typ.Underlying().(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	st, _ := typ.Underlying().(*types.Struct)
	return st
}

// fieldValue is what a struct literal sets a field to, or nil for its zero value.
func fieldValue(info *types.Info, lit *ast.CompositeLit, field string) ast.Expr {
	st := structOf(info.TypeOf(lit))
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if name, ok := kv.Key.(*ast.Ident); ok && name.Name == field {
				return kv.Value
			}
			continue
		}
		if i < st.NumFields() && st.Field(i).Name() == field {
			return elt
		}
	}
	return nil
}

// producedTexts reads the calls that only pass text on, and the returns of the
// module's own functions.
func (s *scanner) producedTexts(fn *function, call *ast.CallExpr, seen map[types.Object]bool) []string {
	if fn.info.Types[call.Fun].IsType() && len(call.Args) == 1 {
		return s.texts(fn, call.Args[0], seen)
	}
	if lit, ok := ast.Unparen(call.Fun).(*ast.FuncLit); ok {
		return s.returnedTexts(fn, returnedBy(lit.Body), seen)
	}
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && id.Name == "append" && fn.info.Types[call.Fun].IsBuiltin() {
		return s.appendedTexts(fn, call, seen)
	}
	called := fn.calledMethod(call)
	if called == nil || called.Pkg() == nil {
		return unknownText()
	}
	name := called.Name()
	switch called.Pkg().Path() {
	case "strings":
		return s.stringsTexts(fn, call, name, seen)
	case "fmt":
		if name == "Sprintf" {
			return s.formatted(fn, call, seen)
		}
		return unknownText()
	case dbPackage:
		if name == "INPlaceholders" {
			return []string{"?"}
		}
	}
	target := s.funcs[called.Origin()]
	if target == nil || seen[called.Origin()] {
		return unknownText()
	}
	seen[called.Origin()] = true
	defer delete(seen, called.Origin())
	return s.returnedTexts(target, target.returned, seen)
}

func (s *scanner) returnedTexts(fn *function, returned []ast.Expr, seen map[types.Object]bool) []string {
	var out []string
	for _, result := range returned {
		out = append(out, s.texts(fn, result, seen)...)
	}
	if len(out) == 0 {
		return unknownText()
	}
	return limited(out)
}

// appendedTexts lists the elements added to a list. The list itself adds none
// when it is the variable the result goes to.
func (s *scanner) appendedTexts(fn *function, call *ast.CallExpr, seen map[types.Object]bool) []string {
	var out []string
	for i, arg := range call.Args {
		if id, ok := ast.Unparen(arg).(*ast.Ident); i == 0 && ok && seen[fn.object(id)] {
			continue
		}
		out = append(out, s.texts(fn, arg, seen)...)
	}
	return limited(out)
}

func (s *scanner) stringsTexts(fn *function, call *ast.CallExpr, name string, seen map[types.Object]bool) []string {
	switch name {
	case "Join", "Repeat", "TrimSuffix", "TrimPrefix", "TrimSpace", "TrimRight", "Trim":
		return s.texts(fn, call.Args[0], seen)
	case "Replace", "ReplaceAll":
		before, after := s.texts(fn, call.Args[1], seen), s.texts(fn, call.Args[2], seen)
		if len(before) != 1 || len(after) != 1 || strings.ContainsRune(before[0], hole) {
			return unknownText()
		}
		var out []string
		for _, text := range s.texts(fn, call.Args[0], seen) {
			out = append(out, strings.ReplaceAll(text, before[0], after[0]))
		}
		return limited(out)
	case "String":
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			return s.texts(fn, sel.X, seen)
		}
	}
	return unknownText()
}

// formatted fills the verbs of a constant format.
func (s *scanner) formatted(fn *function, call *ast.CallExpr, seen map[types.Object]bool) []string {
	format := s.texts(fn, call.Args[0], seen)
	if len(format) != 1 {
		return unknownText()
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
			part := unknownText()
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
		return unknownText()
	}
	return texts
}
