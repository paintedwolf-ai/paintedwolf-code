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
	if name != nil && declaresMarshalJSON(pass.TypesInfo.Defs[name]) {
		return
	}
	if !namesJSONField(st) {
		return
	}
	label := "struct"
	if name != nil {
		label = name.Name
	}
	for _, field := range st.Fields.List {
		if len(field.Names) > 0 || jsonTagName(field) == "-" {
			continue
		}
		embedded := pass.TypesInfo.TypeOf(field.Type)
		if embedded == nil {
			continue
		}
		if method, _, _ := types.LookupFieldOrMethod(embedded, true, nil, "MarshalJSON"); method != nil {
			if _, isFunc := method.(*types.Func); isFunc {
				pass.Reportf(field.Pos(), "%s embeds %s, whose MarshalJSON hides %s's JSON fields", label, types.TypeString(embedded, types.RelativeTo(pass.Pkg)), label)
			}
		}
	}
}

func declaresMarshalJSON(obj types.Object) bool {
	typeName, ok := obj.(*types.TypeName)
	if !ok {
		return false
	}
	named, ok := typeName.Type().(*types.Named)
	if !ok {
		return false
	}
	for i := 0; i < named.NumMethods(); i++ {
		if named.Method(i).Name() == "MarshalJSON" {
			return true
		}
	}
	return false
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
