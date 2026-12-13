package vocabsets

import (
	"github.com/lycaon/lycaon/test/contract/invariants"
	"gopkg.in/yaml.v3"
)

func extractYAMLSets(r *invariants.Run) []LiteralSet {
	files := r.Tree("lycaon/config", ".yaml", ".yml")
	r.Expect(len(files), "YAML files under lycaon/config")
	var out []LiteralSet
	for _, f := range files {
		rel := "lycaon/config/" + f.Rel
		var doc yaml.Node
		if err := yaml.Unmarshal(f.Bytes(), &doc); err != nil {
			r.Fatalf("parse %s: %v", rel, err)
		}
		walkYAMLNode(&doc, rel, "", &out)
	}
	return out
}

func walkYAMLNode(node *yaml.Node, rel, parentKey string, out *[]LiteralSet) {
	if node == nil {
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i].Value
			walkYAMLNode(node.Content[i+1], rel, key, out)
		}
		return
	}
	if node.Kind == yaml.SequenceNode && len(node.Content) >= 2 && parentKey != "requires_facts" && parentKey != "argv" {
		raw := make([]string, 0, len(node.Content))
		allStrings := true
		for _, child := range node.Content {
			if child.Kind != yaml.ScalarNode || child.Tag != "!!str" {
				allStrings = false
				break
			}
			raw = append(raw, child.Value)
		}
		if allStrings {
			members := invariants.SortedMembers(raw)
			if len(members) >= 2 {
				*out = append(*out, LiteralSet{
					File:    rel,
					Line:    node.Line,
					Lang:    "yaml",
					Shape:   "sequence",
					Members: members,
				})
			}
		}
	}
	for _, child := range node.Content {
		walkYAMLNode(child, rel, "", out)
	}
}
