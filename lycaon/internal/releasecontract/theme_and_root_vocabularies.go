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

// virtualRoots reads the labels the projectroot declaration lists, resolving
// each element to its string constant. A tree without the declaration
// predates it and declares no virtual roots to retire.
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
	for _, decl := range file.Decls {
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
		return labels, nil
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
