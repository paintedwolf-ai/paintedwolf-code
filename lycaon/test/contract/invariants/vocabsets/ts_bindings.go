package vocabsets

import (
	"path"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// A resolved import from the generated Den types is evidence of a wire
// domain. Local aliases and arbitrary type assertions cannot prove coverage.
type tsImports struct {
	types       map[string]string
	values      tsConstants
	tables      map[string]string
	groupHelper string
	projections map[string][]string
}

func tsBindings(root *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string, generated tsConstants, modules tsModules) tsImports {
	imports := tsImports{types: map[string]string{}, values: tsConstants{}, tables: map[string]string{}}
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
		resolved := path.Join(path.Dir(rel), module)
		if !ok || (!strings.HasPrefix(module, "./") && !strings.HasPrefix(module, "../")) {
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
				switch resolved {
				case "lycaon-den/src/api/vocab-group.ts":
					if name.Text(src) == "VocabGroupMembers" {
						imports.groupHelper = local.Text(src)
					}
				case "lycaon-den/src/api/vocab-groups.generated.ts":
					imports.tables[local.Text(src)] = modules[resolved][name.Text(src)]
				case "lycaon-den/src/api/types.ts":
					imports.types[local.Text(src)] = name.Text(src)
				case "lycaon-den/src/api/vocab.generated.ts":
					imports.values[local.Text(src)] = generated[name.Text(src)]
				default:
					if domain := modules[resolved][name.Text(src)]; domain != "" {
						imports.types[local.Text(src)] = domain
					}
				}
				return
			}
			for j := 0; j < n.NamedChildCount(); j++ {
				visit(n.NamedChild(j))
			}
		}
		visit(stmt)
	}
	for alias, domain := range modules[rel] {
		imports.types[alias] = domain
	}
	return imports
}

// An assertion or union may accept shapes that do not cover all active keys.
// Limit nested records to the direct body of a non-generic module function.
func (imports tsImports) recordDomain(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, bool) {
	parent := node.Parent()
	if parent == nil {
		return "", false
	}
	var annotation *gotreesitter.Node
	if parent.Type(lang) == "as_expression" && parent.ChildCount() == 3 && parent.Child(2).Text(src) == "const" {
		parent = parent.Parent()
	}
	if parent != nil && parent.Type(lang) == "satisfies_expression" && parent.NamedChildCount() == 2 {
		annotation = parent.NamedChild(1)
		parent = parent.Parent()
		for parent != nil && (parent.Type(lang) == "pair" || parent.Type(lang) == "object") {
			parent = parent.Parent()
		}
		if parent != nil && parent.Type(lang) == "as_expression" && parent.ChildCount() == 3 && parent.Child(2).Text(src) == "const" {
			parent = parent.Parent()
		}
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
	var body *gotreesitter.Node
	if scope != nil && scope.Type(lang) == "statement_block" {
		body = scope
		fn := body.Parent()
		if fn == nil || fn.Type(lang) != "function_declaration" || fn.ChildByFieldName("type_parameters", lang) != nil {
			return "", false
		}
		scope = fn.Parent()
	}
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
			key := args.NamedChild(0).Text(src)
			domain := imports.types[key]
			if domain == "" || shadowsRecord(scope, "", lang, src) || shadowsRecord(body, key, lang, src) {
				return "", false
			}
			return domain, full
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

// Type declarations shadow imports throughout their scope, even when the
// declaration follows the table. Imports may also replace utility types.
func shadowsRecord(scope *gotreesitter.Node, key string, lang *gotreesitter.Language, src []byte) bool {
	if scope == nil {
		return false
	}
	for i := 0; i < scope.NamedChildCount(); i++ {
		stmt := scope.NamedChild(i)
		if stmt.Type(lang) == "export_statement" {
			stmt = stmt.ChildByFieldName("declaration", lang)
			if stmt == nil {
				continue
			}
		}
		switch stmt.Type(lang) {
		case "import_statement":
			if importsRecordUtility(stmt, lang, src) {
				return true
			}
		case "type_alias_declaration", "interface_declaration", "class_declaration", "enum_declaration":
			name := stmt.ChildByFieldName("name", lang)
			if name != nil && (name.Text(src) == "Record" || name.Text(src) == "Readonly" || name.Text(src) == key) {
				return true
			}
		}
	}
	return false
}

func importsRecordUtility(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	switch n.Type(lang) {
	case "import_specifier":
		if alias := n.ChildByFieldName("alias", lang); alias != nil {
			n = alias
		} else {
			n = n.ChildByFieldName("name", lang)
		}
		return n != nil && (n.Text(src) == "Record" || n.Text(src) == "Readonly")
	case "identifier":
		return n.Text(src) == "Record" || n.Text(src) == "Readonly"
	}
	for i := 0; i < n.NamedChildCount(); i++ {
		if importsRecordUtility(n.NamedChild(i), lang, src) {
			return true
		}
	}
	return false
}
