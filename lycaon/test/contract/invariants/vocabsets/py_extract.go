package vocabsets

import (
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/odvcencio/gotreesitter"
)

func extractPythonSets(r *invariants.Run) []LiteralSet {
	files := r.Tree("scripts", ".py")
	var out []LiteralSet
	scanned := 0
	for _, f := range files {
		rel := "scripts/" + f.Rel
		if isTestScriptPath(rel) {
			continue
		}
		scanned++
		src := f.Bytes()
		tree, lang, err := invariants.ParseTreeSitter("python", src)
		if err != nil {
			r.Fatalf("parse %s: %v", rel, err)
		}
		bindings := scanPyPolicyBindings(tree.RootNode(), lang, src)
		walkPyNodeWithBindings(tree.RootNode(), lang, src, rel, bindings, &out)
		tree.Release()
	}
	r.Expect(scanned, "production Python files under scripts/")
	return out
}

func walkPyNode(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string, out *[]LiteralSet) {
	walkPyNodeWithBindings(node, lang, src, rel, scanPyPolicyBindings(node, lang, src), out)
}

func walkPyNodeWithBindings(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, rel string, bindings pyPolicyBindings, out *[]LiteralSet) {
	if node == nil {
		return
	}
	switch node.Type(lang) {
	case "list", "tuple", "set":
		validated := isStockLivePolicyCodeValidation(node, lang, src, bindings)
		if members, ok := pySequenceStringMembers(node, lang, src); ok {
			*out = append(*out, LiteralSet{
				File:                 rel,
				Location:             pyUse(node, lang, src),
				NonSet:               pyNonSet(node, lang, src, members, rel),
				ValidatedPolicyCodes: validated,
				Line:                 int(node.StartPoint().Row) + 1,
				Lang:                 "py",
				Shape:                node.Type(lang),
				Members:              members,
			})
		} else if validated {
			// Single-element validated policy code calls still must reject bogus or retired codes.
			if node.NamedChildCount() == 1 {
				if single, ok := pyStringLiteral(node.NamedChild(0), lang, src); ok && single != "" {
					*out = append(*out, LiteralSet{
						File:                 rel,
						Location:             pyUse(node, lang, src),
						ValidatedPolicyCodes: true,
						Line:                 int(node.StartPoint().Row) + 1,
						Lang:                 "py",
						Shape:                node.Type(lang),
						Members:              []string{single},
					})
				}
			}
		}
	case "dictionary":
		if members, ok := pyDictStringKeyMembers(node, lang, src); ok {
			*out = append(*out, LiteralSet{
				File:     rel,
				Location: pyUse(node, lang, src),
				NonSet:   pyNonSet(node, lang, src, members, rel),
				Line:     int(node.StartPoint().Row) + 1,
				Lang:     "py",
				Shape:    "dict",
				Request:  pySource{lang, src}.requestDestination(node, len(members)),
				Members:  members,
			})
		}
	}
	count := node.NamedChildCount()
	for i := 0; i < count; i++ {
		walkPyNodeWithBindings(node.NamedChild(i), lang, src, rel, bindings, out)
	}
}

// A command's directly supplied argument vector is positional, whereas
// membership checks on a stored list or tuple remain in the selection.
func pyNonSet(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte, members []string, rel string) string {
	if node.Type(lang) == "dictionary" {
		return pyRecordUse(node, lang, src, members, rel)
	}
	parent := node.Parent()
	if parent == nil || parent.Type(lang) != "argument_list" || parent.NamedChildCount() == 0 || parent.NamedChild(0).StartByte() != node.StartByte() {
		return ""
	}
	call := parent.Parent()
	if call == nil || call.Type(lang) != "call" {
		return ""
	}
	fn := call.ChildByFieldName("function", lang)
	if fn == nil {
		return ""
	}
	switch node.Type(lang) {
	case "list", "tuple":
		switch fn.Text(src) {
		case "subprocess.run", "subprocess.Popen", "subprocess.check_output", "subprocess.check_call", "subprocess.call":
			return "process argv"
		}
	}
	return ""
}

func pySequenceStringMembers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) ([]string, bool) {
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
		s, ok := pyStringLiteral(child, lang, src)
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

func pyDictStringKeyMembers(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) ([]string, bool) {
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
		if child.Type(lang) != "pair" {
			return nil, false
		}
		key := child.ChildByFieldName("key", lang)
		if key == nil {
			return nil, false
		}
		s, ok := pyStringLiteral(key, lang, src)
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

func pyStringLiteral(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) (string, bool) {
	if node.Type(lang) != "string" {
		return "", false
	}
	// Reject f-strings with interpolations.
	for i := 0; i < node.NamedChildCount(); i++ {
		if node.NamedChild(i).Type(lang) == "interpolation" {
			return "", false
		}
	}
	raw := node.Text(src)
	// Strip optional string prefix (r, b, u, f, etc.) when no interpolation is present.
	trimmed := strings.TrimLeft(raw, "rRuUbBfF")
	if len(trimmed) < 2 {
		return "", false
	}
	for _, triple := range []string{`"""`, `'''`} {
		if strings.HasPrefix(trimmed, triple) && strings.HasSuffix(trimmed, triple) && len(trimmed) >= 6 {
			return trimmed[3 : len(trimmed)-3], true
		}
	}
	q := trimmed[0]
	if (q != '"' && q != '\'') || trimmed[len(trimmed)-1] != q {
		return "", false
	}
	if q == '"' && !strings.ContainsAny(raw[:len(raw)-len(trimmed)], "rR") {
		if s, err := strconv.Unquote(trimmed); err == nil {
			return s, true
		}
	}
	return trimmed[1 : len(trimmed)-1], true
}
