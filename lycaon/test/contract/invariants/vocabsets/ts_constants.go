package vocabsets

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

type tsConstants map[string]map[string]string

// Resolve the generated spelling, including aliases at the import site. An
// enum member changes the way a value is written, not the selected subset.
func tsGeneratedConstants(r *invariants.Run, src []byte) tsConstants {
	tree, lang, err := invariants.ParseTreeSitter("typescript", src)
	r.Must(err)
	defer tree.Release()
	root := tree.RootNode()
	constants := tsConstants{}
	for i := 0; i < root.NamedChildCount(); i++ {
		stmt := root.NamedChild(i)
		if stmt.Type(lang) != "export_statement" {
			continue
		}
		decl := stmt.ChildByFieldName("declaration", lang)
		if decl == nil || decl.Type(lang) != "lexical_declaration" {
			continue
		}
		for j := 0; j < decl.NamedChildCount(); j++ {
			d := decl.NamedChild(j)
			if d.Type(lang) != "variable_declarator" {
				continue
			}
			name := d.ChildByFieldName("name", lang)
			value := d.ChildByFieldName("value", lang)
			for value != nil && (value.Type(lang) == "as_expression" || value.Type(lang) == "satisfies_expression") {
				value = value.NamedChild(0)
			}
			if value == nil || name == nil || value.Type(lang) != "object" {
				r.Fatalf("unsupported generated vocabulary declaration at line %d", int(d.StartPoint().Row)+1)
			}
			members := map[string]string{}
			for k := 0; k < value.NamedChildCount(); k++ {
				pair := value.NamedChild(k)
				if pair.Type(lang) == "comment" {
					continue
				}
				key, member := pair.ChildByFieldName("key", lang), pair.ChildByFieldName("value", lang)
				if key == nil || member == nil {
					r.Fatalf("unsupported generated vocabulary entry %s", pair.Text(src))
				}
				text, ok := tsStringLiteral(member, lang, src)
				if !ok {
					r.Fatalf("non-string generated vocabulary entry %s", pair.Text(src))
				}
				members[key.Text(src)] = text
			}
			constants[name.Text(src)] = members
		}
	}
	r.Expect(len(constants), "generated TypeScript vocabulary constants")
	return constants
}

func (imports tsImports) tsValue(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, bool) {
	if node.Type(lang) != "member_expression" {
		return tsStringLiteral(node, lang, src)
	}
	object, key := node.ChildByFieldName("object", lang), node.ChildByFieldName("property", lang)
	if object == nil || key == nil || object.Type(lang) != "identifier" {
		return "", false
	}
	value, ok := imports.values[object.Text(src)][key.Text(src)]
	return value, ok
}
