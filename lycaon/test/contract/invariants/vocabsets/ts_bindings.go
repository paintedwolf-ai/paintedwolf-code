package vocabsets

import (
	"path"
	"regexp"
	"strings"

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

var recordKey = regexp.MustCompile(`^Record\s*<\s*([A-Za-z_$][\w$]*)\s*,`)

func (imports tsImports) recordDomain(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, bool) {
	parent := node.Parent()
	for parent != nil && parent.Type(lang) == "as_expression" && strings.TrimSpace(parent.NamedChild(parent.NamedChildCount()-1).Text(src)) == "const" {
		parent = parent.Parent()
	}
	if parent == nil {
		return "", false
	}
	var annotation *gotreesitter.Node
	switch parent.Type(lang) {
	case "variable_declarator":
		annotation = parent.ChildByFieldName("type", lang)
	case "satisfies_expression":
		annotation = parent.NamedChild(parent.NamedChildCount() - 1)
	}
	if annotation == nil {
		return "", false
	}
	text := strings.TrimSpace(strings.TrimPrefix(annotation.Text(src), ":"))
	full := true
	for {
		name, rest, ok := strings.Cut(text, "<")
		if !ok || !strings.HasSuffix(text, ">") {
			return "", false
		}
		switch strings.TrimSpace(name) {
		case "Readonly":
		case "Partial":
			full = false
		default:
			m := recordKey.FindStringSubmatch(text)
			if m == nil {
				return "", false
			}
			return imports[m[1]], full
		}
		text = strings.TrimSpace(strings.TrimSuffix(rest, ">"))
	}
}
