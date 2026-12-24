package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// structField is one field of a declared struct type.
type structField struct {
	pkg, typ, name string
	object         *types.Var
}

func fieldOf(r *invariants.Run, dir, typ, name string) structField {
	pkg := r.TypedPackage(dir)
	if obj := pkg.Types.Scope().Lookup(typ); obj != nil {
		if row, ok := obj.Type().Underlying().(*types.Struct); ok {
			for field := range row.Fields() {
				if field.Name() == name {
					return structField{pkg: pkg.Path, typ: typ, name: name, object: field}
				}
			}
		}
	}
	r.Fatalf("%s has no struct field %s.%s", dir, typ, name)
	return structField{}
}

// fieldWrite is one place that sets a field. value is nil where the write has
// no single expression: a call with several results, a range, or an address.
// pkg is nil for a file that another platform builds.
type fieldWrite struct {
	file  *invariants.GoFile
	pkg   *invariants.TypedPackage
	field structField
	pos   token.Pos
	value ast.Expr
}

func infoOf(pkg *invariants.TypedPackage) *types.Info {
	if pkg == nil {
		return nil
	}
	return pkg.Info
}

// fieldWrites visits every literal, assignment and address that can set one of
// fields. Copying a whole struct sets nothing new. A file that another platform
// builds has no types, so there the type and field are recognized by name.
func fieldWrites(r *invariants.Run, fields []structField, visit func(fieldWrite)) {
	for _, pkg := range r.TypedPackages("internal") {
		for _, f := range pkg.Files {
			eachFieldWrite(pkg, f, fields, visit)
		}
	}
	built := builtFiles(r)
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		if !built[f.Rel] && slices.ContainsFunc(fields, func(field structField) bool {
			return f.Pkg == field.pkg || f.Imports(field.pkg)
		}) {
			eachFieldWrite(nil, f, fields, visit)
		}
	}
}

func eachFieldWrite(pkg *invariants.TypedPackage, f *invariants.GoFile, fields []structField, visit func(fieldWrite)) {
	ast.Inspect(f.Syntax(), func(n ast.Node) bool {
		for _, field := range fields {
			field.writesIn(infoOf(pkg), n, func(pos token.Pos, value ast.Expr) {
				visit(fieldWrite{file: f, pkg: pkg, field: field, pos: pos, value: value})
			})
		}
		return true
	})
}

func (field structField) writesIn(info *types.Info, n ast.Node, report func(token.Pos, ast.Expr)) {
	switch node := n.(type) {
	case *ast.CompositeLit:
		if value := field.literalValue(info, node); value != nil {
			report(node.Pos(), value)
		}
	case *ast.AssignStmt:
		for i, lhs := range node.Lhs {
			if !field.selectedBy(info, lhs) {
				continue
			}
			if len(node.Rhs) == len(node.Lhs) {
				report(lhs.Pos(), node.Rhs[i])
			} else {
				report(lhs.Pos(), nil)
			}
		}
	case *ast.RangeStmt:
		if field.selectedBy(info, node.Key) || field.selectedBy(info, node.Value) {
			report(node.Pos(), nil)
		}
	case *ast.UnaryExpr:
		if node.Op == token.AND && field.selectedBy(info, node.X) {
			report(node.Pos(), nil)
		}
	}
}

// literalValue returns what lit gives the field, keyed or by position.
func (field structField) literalValue(info *types.Info, lit *ast.CompositeLit) ast.Expr {
	if info == nil && invariants.TypeName(lit.Type) != field.typ {
		return nil
	}
	for i, elt := range lit.Elts {
		if kv, keyed := elt.(*ast.KeyValueExpr); keyed {
			key, ok := kv.Key.(*ast.Ident)
			if ok && (info == nil && key.Name == field.name || info != nil && info.Uses[key] == field.object) {
				return kv.Value
			}
		} else if info != nil {
			row, ok := pointee(info.TypeOf(lit)).Underlying().(*types.Struct)
			if ok && i < row.NumFields() && row.Field(i) == field.object {
				return elt
			}
		}
	}
	return nil
}

// selectedBy reports whether expr is the field, or an element of it.
func (field structField) selectedBy(info *types.Info, expr ast.Expr) bool {
	if index, ok := expr.(*ast.IndexExpr); ok {
		expr = index.X
	}
	if expr == nil {
		return false
	}
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if info == nil {
		return sel.Sel.Name == field.name
	}
	return info.Uses[sel.Sel] == field.object
}

// constantFalse reports whether expr can only be false.
func constantFalse(info *types.Info, expr ast.Expr) bool {
	if info == nil {
		id, ok := ast.Unparen(expr).(*ast.Ident)
		return ok && id.Name == "false"
	}
	value := info.Types[expr].Value
	return value != nil && value.Kind() == constant.Bool && !constant.BoolVal(value)
}

// constantPaths finds paths fixed in source in the value of a path list. It
// follows variables within one package, but no parameter, field or call result.
// Without types it reads literals and append only.
type constantPaths struct {
	info     *types.Info
	assigned map[types.Object][]ast.Expr
	seen     map[types.Object]bool
}

func newConstantPaths(pkg *invariants.TypedPackage) *constantPaths {
	info := infoOf(pkg)
	p := &constantPaths{info: info, assigned: map[types.Object][]ast.Expr{}}
	if pkg == nil {
		return p
	}
	record := func(to, from ast.Expr) {
		if index, ok := to.(*ast.IndexExpr); ok {
			to = index.X
		}
		if id, ok := ast.Unparen(to).(*ast.Ident); ok {
			if obj := info.ObjectOf(id); obj != nil {
				p.assigned[obj] = append(p.assigned[obj], from)
			}
		}
	}
	for _, f := range pkg.Files {
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			switch node := n.(type) {
			case *ast.AssignStmt:
				if len(node.Lhs) == len(node.Rhs) {
					for i, lhs := range node.Lhs {
						record(lhs, node.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				if len(node.Names) == len(node.Values) {
					for i, name := range node.Names {
						record(name, node.Values[i])
					}
				}
			}
			return true
		})
	}
	return p
}

func (p *constantPaths) in(expr ast.Expr) bool {
	p.seen = map[types.Object]bool{}
	return p.find(expr)
}

func (p *constantPaths) constant(expr ast.Expr) bool {
	if p.info == nil {
		lit, ok := ast.Unparen(expr).(*ast.BasicLit)
		return ok && lit.Kind == token.STRING && strings.Trim(lit.Value, "\"`") != ""
	}
	value := p.info.Types[expr].Value
	return value != nil && value.Kind() == constant.String && constant.StringVal(value) != ""
}

func (p *constantPaths) find(expr ast.Expr) bool {
	expr = ast.Unparen(expr)
	if p.constant(expr) {
		return true
	}
	switch e := expr.(type) {
	case *ast.CompositeLit:
		return slices.ContainsFunc(e.Elts, func(elt ast.Expr) bool {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			return p.find(elt)
		})
	case *ast.SliceExpr:
		return p.find(e.X)
	case *ast.CallExpr:
		switch p.callee(e) {
		case "append", "slices.Clone", "slices.Concat", "slices.Insert":
			return slices.ContainsFunc(e.Args, p.find)
		case "path/filepath.Join", "path/filepath.Clean":
			return !slices.ContainsFunc(e.Args, func(arg ast.Expr) bool { return !p.find(arg) })
		}
	case *ast.Ident:
		if p.info == nil {
			return false
		}
		obj := p.info.ObjectOf(e)
		if obj == nil || p.seen[obj] {
			return false
		}
		p.seen[obj] = true
		return slices.ContainsFunc(p.assigned[obj], p.find)
	}
	return false
}

func (p *constantPaths) callee(call *ast.CallExpr) string {
	id, ok := ast.Unparen(call.Fun).(*ast.Ident)
	if p.info == nil {
		if ok {
			return id.Name
		}
		return ""
	}
	if ok {
		if builtin, ok := p.info.Uses[id].(*types.Builtin); ok {
			return builtin.Name()
		}
	}
	if fn := calledFunc(p.info, call); fn != nil {
		return fn.FullName()
	}
	return ""
}
