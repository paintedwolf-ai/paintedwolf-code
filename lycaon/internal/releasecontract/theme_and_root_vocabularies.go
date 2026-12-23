package releasecontract

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
)

const (
	themeUnitSchemaPath = "docs/schemas/theme-unit.schema.json"
	projectRootsPath    = "lycaon/internal/projectroot/roots.go"
)

// virtualRootDeclaration is the projectroot variable that lists every host
// namespace agents address like roots.
const virtualRootDeclaration = "virtualRootLabels"

type schemaNode struct {
	Type       any                   `json:"type"`
	Properties map[string]schemaNode `json:"properties"`
}

// themeKeys lists every property path a theme unit may set, with its JSON type.
// Theme units refuse unknown keys, so a removed or retyped path breaks themes
// written for the release.
func themeKeys(source releaseSource) (map[string]string, error) {
	raw, err := source.show(themeUnitSchemaPath)
	if err != nil {
		return nil, err
	}
	var root schemaNode
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("%s: %w", themeUnitSchemaPath, err)
	}
	if len(root.Properties) == 0 {
		return nil, fmt.Errorf("%s declares no properties", themeUnitSchemaPath)
	}
	keys := map[string]string{}
	var walk func(prefix string, node schemaNode) error
	walk = func(prefix string, node schemaNode) error {
		for name, child := range node.Properties {
			key := prefix + name
			signature, err := json.Marshal(child.Type)
			if err != nil {
				return err
			}
			keys[key] = string(signature)
			if err := walk(key+"/", child); err != nil {
				return err
			}
		}
		return nil
	}
	return keys, walk("", root)
}

func virtualRoots(source releaseSource) (map[string]string, error) {
	raw, err := source.show(projectRootsPath)
	if err != nil {
		return nil, err
	}
	file, err := parser.ParseFile(token.NewFileSet(), projectRootsPath, raw, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	constants := map[string]string{}
	var elements []ast.Expr
	declared := false
	var predicate *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "IsVirtualRootLabel" && fn.Recv == nil {
			predicate = fn
		}
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			value, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, name := range value.Names {
				if i >= len(value.Values) {
					continue
				}
				switch {
				case gen.Tok == token.CONST:
					if literal, ok := value.Values[i].(*ast.BasicLit); ok && literal.Kind == token.STRING {
						constants[name.Name], _ = strconv.Unquote(literal.Value)
					}
				case gen.Tok == token.VAR && name.Name == virtualRootDeclaration:
					list, ok := value.Values[i].(*ast.CompositeLit)
					if !ok {
						return nil, fmt.Errorf("%s: %s is not a list literal", projectRootsPath, virtualRootDeclaration)
					}
					declared, elements = true, list.Elts
				}
			}
		}
	}
	labels := map[string]string{}
	if !declared {
		element, err := releasedVirtualRoot(predicate)
		if err != nil {
			return nil, err
		}
		elements = []ast.Expr{element}
	}
	for _, element := range elements {
		ident, ok := element.(*ast.Ident)
		label, known := "", false
		if ok {
			label, known = constants[ident.Name]
		}
		if !known || label == "" {
			return nil, fmt.Errorf("%s: %s lists an element that is not a string constant", projectRootsPath, virtualRootDeclaration)
		}
		labels[label] = ""
	}
	if len(labels) == 0 {
		return nil, fmt.Errorf("%s: %s declares no virtual roots", projectRootsPath, virtualRootDeclaration)
	}
	return labels, nil
}

// The released predicate identifies the namespace directly by comparison.
func releasedVirtualRoot(fn *ast.FuncDecl) (ast.Expr, error) {
	invalid := fmt.Errorf("%s: missing or unsupported virtual root declaration", projectRootsPath)
	if fn == nil || fn.Body == nil || len(fn.Body.List) != 1 || len(fn.Type.Params.List) != 1 || len(fn.Type.Params.List[0].Names) != 1 {
		return nil, invalid
	}
	ret, ok := fn.Body.List[0].(*ast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return nil, invalid
	}
	match := func(expr ast.Expr, name string, count int) []ast.Expr {
		call, ok := expr.(*ast.CallExpr)
		if !ok || len(call.Args) != count {
			return nil
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != name {
			return nil
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || pkg.Name != "strings" {
			return nil
		}
		return call.Args
	}
	equal := match(ret.Results[0], "EqualFold", 2)
	if equal == nil {
		return nil, invalid
	}
	trim := match(equal[0], "TrimSpace", 1)
	if trim == nil {
		return nil, invalid
	}
	arg, ok := trim[0].(*ast.Ident)
	if !ok || arg.Name != fn.Type.Params.List[0].Names[0].Name {
		return nil, invalid
	}
	return equal[1], nil
}
