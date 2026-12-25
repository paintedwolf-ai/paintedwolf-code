package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"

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
