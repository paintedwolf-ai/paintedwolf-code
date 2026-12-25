package vocabsets

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

type tsModules map[string]map[string]string

// A generated table declares which key domain its group lists cover.
func tsGroupTables(r *invariants.Run, src []byte) map[string]string {
	tree, lang, err := invariants.ParseTreeSitter("typescript", src)
	r.Must(err)
	defer tree.Release()
	tables := map[string]string{}
	for _, decl := range tsExports(tree.RootNode(), lang, "lexical_declaration") {
		if decl.NamedChildCount() != 1 {
			continue
		}
		binding := decl.NamedChild(0)
		name := binding.ChildByFieldName("name", lang)
		value := binding.ChildByFieldName("value", lang)
		if name == nil || value == nil || value.Type(lang) != "satisfies_expression" || value.NamedChildCount() != 2 {
			continue
		}
		args := tsTypeArgs(value.NamedChild(1), "Record", lang, src)
		if args != nil && args.NamedChild(0).Type(lang) == "type_identifier" {
			tables[name.Text(src)] = args.NamedChild(0).Text(src)
		}
	}
	return tables
}

// Only an exported application of the imported group helper to a generated
// table and a literal group can be followed across module boundaries.
func tsGroupAliases(r *invariants.Run, src []byte, rel string, modules tsModules) map[string]string {
	tree, lang, err := invariants.ParseTreeSitter("typescript", src)
	r.Must(err)
	defer tree.Release()
	imports := tsBindings(tree.RootNode(), lang, src, rel, nil, modules)
	aliases := map[string]string{}
	for _, decl := range tsExports(tree.RootNode(), lang, "type_alias_declaration") {
		name := decl.ChildByFieldName("name", lang)
		args := tsTypeArgs(decl.ChildByFieldName("value", lang), imports.groupHelper, lang, src)
		if name == nil || args == nil || decl.ChildByFieldName("type_parameters", lang) != nil {
			continue
		}
		query, literal := args.NamedChild(0), args.NamedChild(1)
		if query.Type(lang) != "type_query" || query.NamedChildCount() != 1 || literal.Type(lang) != "literal_type" || literal.NamedChildCount() != 1 {
			continue
		}
		domain := imports.tables[query.NamedChild(0).Text(src)]
		group, ok := tsStringLiteral(literal.NamedChild(0), lang, src)
		if domain != "" && ok {
			aliases[name.Text(src)] = domain + "." + group
		}
	}
	return aliases
}

func tsExports(root *gotreesitter.Node, lang *gotreesitter.Language, kind string) []*gotreesitter.Node {
	var decls []*gotreesitter.Node
	for i := 0; i < root.NamedChildCount(); i++ {
		stmt := root.NamedChild(i)
		if stmt.Type(lang) == "export_statement" {
			if d := stmt.ChildByFieldName("declaration", lang); d != nil && d.Type(lang) == kind {
				decls = append(decls, d)
			}
		}
	}
	return decls
}

func tsTypeArgs(n *gotreesitter.Node, name string, lang *gotreesitter.Language, src []byte) *gotreesitter.Node {
	if n == nil || n.Type(lang) != "generic_type" || n.NamedChildCount() != 2 || n.NamedChild(0).Text(src) != name {
		return nil
	}
	args := n.NamedChild(1)
	if args.Type(lang) != "type_arguments" || args.NamedChildCount() != 2 {
		return nil
	}
	return args
}
