package vocabsets

import (
	"path"

	"github.com/odvcencio/gotreesitter"
)

// A resolved import from the generated Den types is evidence of a wire
// domain. Local aliases and arbitrary type assertions cannot prove coverage.
type tsImports map[string]string

func tsTypeImports(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string) tsImports {
	imports := tsImports{}
	for i := 0; i < root.NamedChildCount(); i++ {
		stmt := root.NamedChild(i)
		if stmt.Type(lang) != "import_statement" {
			continue
		}
		source := stmt.ChildByFieldName("source", lang)
		if source == nil {
			continue
		}
		module, ok := unquoteJSString(source.Text(src))
		if !ok || path.Join(path.Dir(rel), module) != "lycaon-den/src/api/types.ts" {
			continue
		}
		var visit func(*gotreesitter.Node)
		visit = func(n *gotreesitter.Node) {
			if n.Type(lang) == "import_specifier" {
				name := n.ChildByFieldName("name", lang)
				if name == nil {
					return
				}
				local := n.ChildByFieldName("alias", lang)
				if local == nil {
					local = name
				}
				imports[local.Text(src)] = name.Text(src)
				return
			}
			for j := 0; j < n.NamedChildCount(); j++ {
				visit(n.NamedChild(j))
			}
		}
		visit(stmt)
	}
	return imports
}

// Only a direct module-level declaration is eligible. A nested scope can
// introduce a different domain or shadow Record, and an assertion or union
// may accept shapes that do not cover all active keys.
func (imports tsImports) recordDomain(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, bool) {
	parent := node.Parent()
	if parent == nil {
		return "", false
	}
	var annotation *gotreesitter.Node
	if parent.Type(lang) == "as_expression" && parent.NamedChildCount() == 2 && parent.NamedChild(1).Text(src) == "const" {
		parent = parent.Parent()
	}
	if parent != nil && parent.Type(lang) == "satisfies_expression" && parent.NamedChildCount() == 2 {
		annotation = parent.NamedChild(1)
		parent = parent.Parent()
	}
	if parent == nil || parent.Type(lang) != "variable_declarator" {
		return "", false
	}
	if annotation == nil {
		a := parent.ChildByFieldName("type", lang)
		if a == nil || a.NamedChildCount() != 1 {
			return "", false
		}
		annotation = a.NamedChild(0)
	}
	decl := parent.Parent()
	if decl == nil || decl.Type(lang) != "lexical_declaration" {
		return "", false
	}
	scope := decl.Parent()
	if scope != nil && scope.Type(lang) == "export_statement" {
		scope = scope.Parent()
	}
	if scope == nil || scope.Type(lang) != "program" {
		return "", false
	}
	full := true
	for annotation.Type(lang) == "generic_type" && annotation.NamedChildCount() == 2 {
		name, args := annotation.NamedChild(0), annotation.NamedChild(1)
		if name.Type(lang) != "type_identifier" || args.Type(lang) != "type_arguments" {
			return "", false
		}
		switch name.Text(src) {
		case "Record":
			if args.NamedChildCount() != 2 || args.NamedChild(0).Type(lang) != "type_identifier" {
				return "", false
			}
			return imports[args.NamedChild(0).Text(src)], full
		case "Partial":
			full = false
		case "Readonly":
		default:
			return "", false
		}
		if args.NamedChildCount() != 1 {
			return "", false
		}
		annotation = args.NamedChild(0)
	}
	return "", false
}
