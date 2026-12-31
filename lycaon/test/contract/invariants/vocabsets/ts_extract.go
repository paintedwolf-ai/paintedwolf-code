package vocabsets

import (
	"bytes"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

func extractTSSets(r *invariants.Run) []LiteralSet {
	var files []invariants.TreeFile
	for _, root := range denRoots {
		for _, file := range r.Tree(root, ".ts", ".tsx") {
			file.Rel = path.Join(root, file.Rel)
			files = append(files, file)
		}
	}
	generated := tsConstants{}
	modules := tsModules{}
	projections := generatedRecordDomains(r, modules)
	for _, file := range files {
		if file.Rel == "lycaon-den/src/api/vocab-groups.generated.ts" {
			modules[file.Rel] = tsGroupTables(r, file.Bytes())
		}
		if file.Rel == "lycaon-den/src/api/vocab.generated.ts" {
			generated = tsGeneratedConstants(r, file.Bytes())
		}
	}
	for _, file := range files {
		if path.Ext(file.Rel) != ".ts" || !bytes.Contains(file.Bytes(), []byte("VocabGroupMembers")) {
			continue
		}
		modules[file.Rel] = tsGroupAliases(r, file.Bytes(), file.Rel, modules)
	}
	var out []LiteralSet
	scanned := 0
	for _, f := range files {
		rel := f.Rel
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
		imports := tsBindings(tree.RootNode(), lang, src, rel, generated, modules)
		imports.projections = projections
		walkTSNode(tree.RootNode(), lang, src, rel, imports, &out)
		tree.Release()
	}
	r.Expect(scanned, "production TypeScript files")
	return out
}

func walkTSNode(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string, imports tsImports, out *[]LiteralSet) {
	if node == nil {
		return
	}
	switch node.Type(lang) {
	case "array":
		if members, ok := imports.tsArrayStringMembers(node, lang, src); ok {
			*out = append(*out, LiteralSet{
				File:     rel,
				Line:     int(node.StartPoint().Row) + 1,
				Lang:     "ts",
				Shape:    "array",
				Location: tsCollectionBinding(node, lang, src),
				Members:  members,
			})
		}
	case "object":
		if members, exhaustive, ok := imports.tsObjectStringKeyMembers(node, lang, src); ok {
			domain, full := imports.recordDomain(node, lang, src)
			nonSet := ""
			if full && slices.Equal(members, imports.projections[domain]) {
				nonSet = "complete Record over a generated literal union"
			}
			shape := "record"
			if exhaustive {
				shape = "typed-record"
			}
			*out = append(*out, LiteralSet{
				File:       rel,
				Line:       int(node.StartPoint().Row) + 1,
				Lang:       "ts",
				Shape:      shape,
				Location:   tsCollectionBinding(node, lang, src),
				Domain:     domain,
				Exhaustive: full,
				NonSet:     nonSet,
				Members:    members,
			})
		}
	}
	count := node.NamedChildCount()
	for i := 0; i < count; i++ {
		walkTSNode(node.NamedChild(i), lang, src, rel, imports, out)
	}
}

func (imports tsImports) tsArrayStringMembers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) ([]string, bool) {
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
		s, ok := imports.tsValue(child, lang, src)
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

func (imports tsImports) tsObjectStringKeyMembers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) ([]string, bool, bool) {
	count := node.NamedChildCount()
	if count < 2 {
		return nil, false, false
	}
	isRecord, isPartial := classifyRecordTypedObject(node, lang, src)
	raw := make([]string, 0, count)
	for i := 0; i < count; i++ {
		child := node.NamedChild(i)
		if child.Type(lang) == "comment" {
			continue
		}
		if child.Type(lang) != "pair" {
			return nil, false, false
		}
		key := child.ChildByFieldName("key", lang)
		if key == nil {
			return nil, false, false
		}
		if key.Type(lang) == "computed_property_name" && key.NamedChildCount() == 1 {
			key = key.NamedChild(0)
			if key.Type(lang) == "identifier" {
				return nil, false, false
			}
		}
		if s, ok := imports.tsValue(key, lang, src); ok {
			raw = append(raw, s)
			continue
		}
		if isRecord && key.Type(lang) == "property_identifier" {
			raw = append(raw, key.Text(src))
			continue
		}
		return nil, false, false
	}
	members := invariants.SortedMembers(raw)
	if len(members) < 2 {
		return nil, false, false
	}
	return members, isRecord && !isPartial, true
}

func classifyRecordTypedObject(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (isRecord, isPartial bool) {
	parent := node.Parent()
	if parent == nil {
		return false, false
	}
	var text string
	switch parent.Type(lang) {
	case "satisfies_expression", "as_expression":
		text = parent.Text(src)
	case "variable_declarator":
		typeNode := parent.ChildByFieldName("type", lang)
		if typeNode == nil {
			return false, false
		}
		text = typeNode.Text(src)
	default:
		return false, false
	}
	if !strings.Contains(text, "Record<") {
		return false, false
	}
	return true, strings.Contains(text, "Partial<")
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
			return unescapeJSString(text[1 : len(text)-1]), true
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
	return unescapeJSString(raw[1 : len(raw)-1]), true
}

func unescapeJSString(inner string) string {
	if !strings.ContainsRune(inner, '\\') {
		return inner
	}
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] != '\\' || i+1 >= len(inner) {
			b.WriteByte(inner[i])
			continue
		}
		i++
		switch inner[i] {
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case '0':
			b.WriteByte(0)
		case '\n':
			// Line continuation.
		case '\r':
			if i+1 < len(inner) && inner[i+1] == '\n' {
				i++
			}
		case 'x':
			if i+2 < len(inner) {
				if v, err := strconv.ParseUint(inner[i+1:i+3], 16, 8); err == nil {
					b.WriteRune(rune(v))
					i += 2
					continue
				}
			}
			b.WriteByte('x')
		case 'u':
			if i+1 < len(inner) && inner[i+1] == '{' {
				if end := strings.IndexByte(inner[i+2:], '}'); end > 0 {
					if v, err := strconv.ParseUint(inner[i+2:i+2+end], 16, 32); err == nil && v <= 0x10FFFF {
						b.WriteRune(rune(v))
						i += 2 + end
						continue
					}
				}
			} else if i+4 < len(inner) {
				if v, err := strconv.ParseUint(inner[i+1:i+5], 16, 16); err == nil {
					b.WriteRune(rune(v))
					i += 4
					continue
				}
			}
			b.WriteByte('u')
		default:
			b.WriteByte(inner[i])
		}
	}
	return b.String()
}

func tsCollectionBinding(n *gotreesitter.Node, lang *gotreesitter.Language, src []byte) string {
	p := n.Parent()
	for p != nil && (p.Type(lang) == "as_expression" || p.Type(lang) == "satisfies_expression") {
		p = p.Parent()
	}
	if p != nil && p.Type(lang) == "arguments" && p.Parent() != nil && p.Parent().Type(lang) == "new_expression" {
		constructor := p.Parent().ChildByFieldName("constructor", lang)
		if owner := tsCollectionBinding(p.Parent(), lang, src); owner != "" && constructor != nil {
			return owner + "/new " + constructor.Text(src)
		}
	}
	suffix := ""
	if p != nil && p.Type(lang) == "pair" {
		key := p.ChildByFieldName("key", lang)
		if key == nil || key.Type(lang) != "property_identifier" || p.Parent() == nil || p.Parent().Type(lang) != "object" {
			return ""
		}
		suffix = "." + key.Text(src)
		object := p.Parent()
		list := object.Parent()
		if list != nil && list.Type(lang) == "array" {
			owner := tsCollectionBinding(list, lang, src)
			for j := 0; owner != "" && j < object.NamedChildCount(); j++ {
				entry := object.NamedChild(j)
				id := entry.ChildByFieldName("key", lang)
				val := entry.ChildByFieldName("value", lang)
				if id != nil && val != nil && id.Text(src) == "id" {
					if value, ok := tsStringLiteral(val, lang, src); ok {
						return owner + "[" + value + "]" + suffix
					}
				}
			}
		}
		p = p.Parent().Parent()
	}
	if p == nil || p.Type(lang) != "variable_declarator" {
		return ""
	}
	name := p.ChildByFieldName("name", lang)
	decl := p.Parent()
	if name == nil || decl == nil || decl.Parent() == nil {
		return ""
	}
	container := decl.Parent()
	if container.Type(lang) == "export_statement" {
		container = container.Parent()
	}
	if container != nil && container.Type(lang) == "program" {
		return name.Text(src) + suffix
	}
	for enclosing := container; enclosing != nil; enclosing = enclosing.Parent() {
		switch enclosing.Type(lang) {
		case "function_declaration":
			if fn := enclosing.ChildByFieldName("name", lang); fn != nil {
				return fn.Text(src) + "/" + name.Text(src) + suffix
			}
			return ""
		case "arrow_function", "function_expression", "method_definition":
			return ""
		}
	}
	return ""
}
