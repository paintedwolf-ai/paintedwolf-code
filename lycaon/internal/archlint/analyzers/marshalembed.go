package analyzers

import (
	"go/ast"
	"go/types"
	"reflect"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// MarshalEmbed reports a struct that names JSON fields and embeds a type with
// MarshalJSON: the promoted method encodes only the embedded value, so the
// struct's own fields never reach the JSON. Generated wire DTOs gain
// MarshalJSON when their schema adds a required array or map, so an embedding
// that was safe can start dropping fields without any change at its site.
var MarshalEmbed = &analysis.Analyzer{
	Name: "marshalembed",
	Doc:  "report structs with JSON fields that embed a type whose MarshalJSON hides them",
	Run:  runMarshalEmbed,
}

func runMarshalEmbed(pass *analysis.Pass) (any, error) {
	for _, file := range productionFiles(pass) {
		named := make(map[*ast.StructType]*ast.Ident)
		ast.Inspect(file, func(n ast.Node) bool {
			if spec, ok := n.(*ast.TypeSpec); ok {
				if st, ok := spec.Type.(*ast.StructType); ok {
					named[st] = spec.Name
				}
			}
			return true
		})
		ast.Inspect(file, func(n ast.Node) bool {
			if st, ok := n.(*ast.StructType); ok {
				reportMarshalEmbed(pass, st, named[st])
			}
			return true
		})
	}
	return nil, nil
}

func reportMarshalEmbed(pass *analysis.Pass, st *ast.StructType, name *ast.Ident) {
	if !namesJSONField(st) {
		return
	}
	var outerType types.Type
	label := "struct"
	if name != nil {
		label = name.Name
		if obj := pass.TypesInfo.Defs[name]; obj != nil {
			outerType = obj.Type()
		}
	} else {
		outerType = pass.TypesInfo.TypeOf(st)
	}
	if outerType == nil {
		return
	}
	method, index, _ := types.LookupFieldOrMethod(outerType, true, nil, "MarshalJSON")
	if method == nil || len(index) <= 1 {
		return
	}
	if _, isFunc := method.(*types.Func); !isFunc {
		return
	}
	field := fieldAtIndex(st, index[0])
	if field == nil {
		return
	}
	embedded := pass.TypesInfo.TypeOf(field.Type)
	if embedded == nil {
		return
	}
	pass.Reportf(field.Pos(), "%s embeds %s, whose MarshalJSON hides %s's JSON fields", label, types.TypeString(embedded, types.RelativeTo(pass.Pkg)), label)
}

func fieldAtIndex(st *ast.StructType, idx int) *ast.Field {
	pos := 0
	for _, field := range st.Fields.List {
		n := len(field.Names)
		if n == 0 {
			n = 1
		}
		if idx < pos+n {
			return field
		}
		pos += n
	}
	return nil
}

// namesJSONField reports whether a named field of the struct declares a JSON
// name, the sign that the struct is itself encoded.
func namesJSONField(st *ast.StructType) bool {
	for _, field := range st.Fields.List {
		if name := jsonTagName(field); len(field.Names) > 0 && name != "" && name != "-" {
			return true
		}
	}
	return false
}

func jsonTagName(field *ast.Field) string {
	if field.Tag == nil {
		return ""
	}
	tag, err := strconv.Unquote(field.Tag.Value)
	if err != nil {
		return ""
	}
	name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
	return name
}
