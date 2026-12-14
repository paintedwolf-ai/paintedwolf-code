package vocabsets

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

// Generated wire, shell and fact types are closed unions. A Record over one of
// these imports must project every member to qualify as a display or behavior
// table. A local union with the same spelling is not a declaration source.
func generatedRecordDomains(r *invariants.Run, modules tsModules) map[string][]string {
	domains := map[string][]string{}
	enums, err := r.Corpus.OpenAPI().Enums()
	r.Must(err)
	for name, members := range enums {
		if _, indexed := r.Vocabularies().ByName(name); !indexed {
			domains[name] = invariants.SortedMembers(members)
		}
	}
	load := func(rel string, src []byte) {
		tree, lang, err := invariants.ParseTreeSitter("typescript", src)
		r.Must(err)
		defer tree.Release()
		modules[rel] = map[string]string{}
		for _, decl := range tsExports(tree.RootNode(), lang, "type_alias_declaration") {
			name := decl.ChildByFieldName("name", lang)
			value := decl.ChildByFieldName("value", lang)
			if name == nil || value == nil || decl.ChildByFieldName("type_parameters", lang) != nil {
				continue
			}
			values, ok := literalUnion(value, lang, src)
			if !ok || len(values) < 2 {
				continue
			}
			key := rel + "#" + name.Text(src)
			modules[rel][name.Text(src)] = key
			if members := invariants.SortedMembers(values); len(members) == len(values) {
				domains[key] = members
			}
		}
	}
	for _, rel := range []string{
		"lycaon-den/src/contributions/contribution-facts.generated.ts",
		"lycaon-den/src/shortcuts/reserved-chords.generated.ts",
	} {
		load(rel, r.Bytes(rel))
	}
	for _, f := range r.Tree("lycaon-den/shared", ".ts") {
		if f.Rel == "shell-vocabulary.generated.ts" {
			load("lycaon-den/shared/"+f.Rel, f.Bytes())
		}
	}
	return domains
}

func literalUnion(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) ([]string, bool) {
	switch node.Type(lang) {
	case "union_type":
		var values []string
		for i := 0; i < node.NamedChildCount(); i++ {
			child := node.NamedChild(i)
			if child.Type(lang) == "comment" {
				continue
			}
			part, ok := literalUnion(child, lang, src)
			if !ok {
				return nil, false
			}
			values = append(values, part...)
		}
		return values, len(values) > 0
	case "literal_type":
		if node.NamedChildCount() == 1 {
			value, ok := tsStringLiteral(node.NamedChild(0), lang, src)
			return []string{value}, ok
		}
	}
	return nil, false
}
