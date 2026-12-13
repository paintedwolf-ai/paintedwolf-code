package vocabsets

import (
	"path"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

func extractTSSets(r *invariants.Run) []LiteralSet {
	files := r.Tree("lycaon-den/src", ".ts", ".tsx")
	var out []LiteralSet
	scanned := 0
	for _, f := range files {
		rel := "lycaon-den/src/" + f.Rel
		if isTestDenPath(rel) || isGeneratedPath(rel) {
			continue
		}
		scanned++
		langName := "typescript"
		if path.Ext(rel) == ".tsx" {
			langName = "tsx"
		}
		src := f.Bytes()
		tree, lang, err := invariants.ParseTreeSitter(langName, src)
		if err != nil {
			r.Fatalf("parse %s: %v", rel, err)
		}
		walkTSNode(tree.RootNode(), lang, src, rel, &out)
		tree.Release()
	}
	r.Expect(scanned, "production TypeScript files")
	return out
}

func walkTSNode(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string, out *[]LiteralSet) {
	if node == nil {
		return
	}
	switch node.Type(lang) {
	case "array":
		if members, ok := tsArrayStringMembers(node, lang, src); ok {
			*out = append(*out, LiteralSet{
				File:    rel,
				Line:    int(node.StartPoint().Row) + 1,
				Lang:    "ts",
				Shape:   "array",
				Members: members,
			})
		}
	case "object":
		if members, ok := tsObjectStringKeyMembers(node, lang, src); ok {
			*out = append(*out, LiteralSet{
				File:    rel,
				Line:    int(node.StartPoint().Row) + 1,
				Lang:    "ts",
				Shape:   "record",
				Members: members,
			})
		}
	}
	count := node.NamedChildCount()
	for i := 0; i < count; i++ {
		walkTSNode(node.NamedChild(i), lang, src, rel, out)
	}
}

func tsArrayStringMembers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) ([]string, bool) {
	count := node.NamedChildCount()
	if count < 2 {
		return nil, false
	}
	raw := make([]string, 0, count)
	for i := 0; i < count; i++ {
		child := node.NamedChild(i)
		if child.Type(lang) == "comment" {
			continue
		}
		s, ok := tsStringLiteral(child, lang, src)
		if !ok {
			return nil, false
		}
		raw = append(raw, s)
	}
	members := invariants.SortedMembers(raw)
	if len(members) < 2 {
		return nil, false
	}
	return members, true
}

func tsObjectStringKeyMembers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) ([]string, bool) {
	count := node.NamedChildCount()
	if count < 2 {
		return nil, false
	}
	isRecord := isRecordTypedObject(node, lang, src)
	raw := make([]string, 0, count)
	for i := 0; i < count; i++ {
		child := node.NamedChild(i)
		if child.Type(lang) == "comment" {
			continue
		}
		if child.Type(lang) != "pair" {
			return nil, false
		}
		key := child.ChildByFieldName("key", lang)
		if key == nil {
			return nil, false
		}
		if s, ok := tsStringLiteral(key, lang, src); ok {
			raw = append(raw, s)
			continue
		}
		if isRecord && key.Type(lang) == "property_identifier" {
			raw = append(raw, key.Text(src))
			continue
		}
		return nil, false
	}
	members := invariants.SortedMembers(raw)
	if len(members) < 2 {
		return nil, false
	}
	return members, true
}

func isRecordTypedObject(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) bool {
	parent := node.Parent()
	if parent == nil {
		return false
	}
	if parent.Type(lang) == "satisfies_expression" || parent.Type(lang) == "as_expression" {
		return strings.Contains(parent.Text(src), "Record<")
	}
	if parent.Type(lang) == "variable_declarator" {
		typeNode := parent.ChildByFieldName("type", lang)
		return typeNode != nil && strings.Contains(typeNode.Text(src), "Record<")
	}
	return false
}

func tsStringLiteral(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, bool) {
	switch node.Type(lang) {
	case "string":
		return unquoteJSString(node.Text(src))
	case "template_string":
		// Reject template strings with interpolations.
		for i := 0; i < node.NamedChildCount(); i++ {
			if node.NamedChild(i).Type(lang) == "template_substitution" {
				return "", false
			}
		}
		text := node.Text(src)
		if len(text) >= 2 && text[0] == '`' && text[len(text)-1] == '`' {
			return text[1 : len(text)-1], true
		}
	}
	return "", false
}

func unquoteJSString(raw string) (string, bool) {
	if len(raw) < 2 {
		return "", false
	}
	q := raw[0]
	if (q != '"' && q != '\'') || raw[len(raw)-1] != q {
		return "", false
	}
	if q == '"' {
		if s, err := strconv.Unquote(raw); err == nil {
			return s, true
		}
	}
	inner := raw[1 : len(raw)-1]
	inner = strings.ReplaceAll(inner, `\'`, `'`)
	inner = strings.ReplaceAll(inner, `\\`, `\`)
	return inner, true
}
