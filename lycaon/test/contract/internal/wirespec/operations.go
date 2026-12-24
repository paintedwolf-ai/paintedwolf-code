package wirespec

import (
	"go/ast"
	"go/token"
	"regexp"
	"strings"
)

var pathParamRE = regexp.MustCompile(`\{[^}]+\}`)

// Operations maps each generated operation variable in
// internal/api/operations.generated.go to its route and operationId.
func Operations(file *ast.File) map[string]Route {
	operations := map[string]Route{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok || len(value.Names) != 1 || len(value.Values) != 1 {
				continue
			}
			literal, ok := value.Values[0].(*ast.CompositeLit)
			if !ok {
				continue
			}
			route := Route{}
			for _, element := range literal.Elts {
				field, ok := element.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				name, ok := field.Key.(*ast.Ident)
				text, textOK := field.Value.(*ast.BasicLit)
				if !ok || !textOK || text.Kind != token.STRING {
					continue
				}
				value := strings.Trim(text.Value, `"`)
				switch name.Name {
				case "ID":
					route.OperationID = value
				case "Method":
					route.Method = value
				case "Path":
					route.Path = value
				}
			}
			if route.Method != "" && route.Path != "" {
				operations[value.Names[0].Name] = route
			}
		}
	}
	return operations
}

func normalizeRoutePath(path string) string {
	return pathParamRE.ReplaceAllString(path, "{}")
}

func RouteKey(method, path string) string {
	return method + " " + normalizeRoutePath(path)
}
