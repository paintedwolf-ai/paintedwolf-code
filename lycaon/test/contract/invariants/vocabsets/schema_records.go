package vocabsets

import (
	"go/ast"
	"go/types"
)

// JSON Schema envelopes carry fields; the properties inside them still
// declare a vocabulary. Require a concrete schema value AND a direct
// schema destination. A local schema variable can also be used for lookup.
func schemaRecord(info *types.Info, lit *ast.CompositeLit, parents []ast.Node, module string) bool {
	if len(parents) < 2 || !concreteSchema(info, lit) {
		return false
	}
	n := len(parents)
	if field, ok := parents[n-1].(*ast.KeyValueExpr); ok && field.Value == lit {
		if outer, ok := parents[n-2].(*ast.CompositeLit); ok {
			if id, ok := field.Key.(*ast.Ident); ok && id.Name == "ArgsSchema" {
				t, ok := info.TypeOf(outer).(*types.Named)
				return ok && t.Obj().Pkg() != nil && t.Obj().Pkg().Path() == module+"/internal/tools" && t.Obj().Name() == "ToolMeta"
			}
		}
	}
	// The theme generator's color schemas return an object directly.
	// Only that object and the schemas of its immediate properties qualify.
	var target ast.Expr = lit
	if n >= 5 {
		entry, pair := parents[n-1].(*ast.KeyValueExpr)
		props, properties := parents[n-3].(*ast.KeyValueExpr)
		root, object := parents[n-4].(*ast.CompositeLit)
		if pair && properties && object && entry.Value == lit && props.Value == parents[n-2] {
			key, _ := goStringLiteral(props.Key, info)
			if key == "properties" && concreteSchema(info, root) {
				target = root
				n -= 4
			}
		}
	}
	if n < 3 {
		return false
	}
	ret, direct := parents[n-1].(*ast.ReturnStmt)
	fn, declared := parents[n-3].(*ast.FuncDecl)
	if !direct || len(ret.Results) != 1 || ret.Results[0] != target || !declared || fn.Recv != nil {
		return false
	}
	obj := info.Defs[fn.Name]
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == module+"/cmd/codegen-theme-tokens" &&
		(fn.Name.Name == "windowColorsSchema" || fn.Name.Name == "agentColorsSchema")
}

func concreteSchema(info *types.Info, lit *ast.CompositeLit) bool {
	var kind string
	var object, pattern bool
	for _, element := range lit.Elts {
		pair, ok := element.(*ast.KeyValueExpr)
		if !ok {
			return false
		}
		key, _ := goStringLiteral(pair.Key, info)
		switch key {
		case "type":
			kind, _ = goStringLiteral(pair.Value, info)
		case "properties":
			props, ok := pair.Value.(*ast.CompositeLit)
			if !ok || info.TypeOf(props) == nil {
				return false
			}
			_, object = info.TypeOf(props).Underlying().(*types.Map)
		case "pattern":
			value, _ := goStringLiteral(pair.Value, info)
			pattern = value != ""
		case "description", "additionalProperties", "required":
		default:
			return false
		}
	}
	return kind == "object" && object || kind == "string" && pattern
}
