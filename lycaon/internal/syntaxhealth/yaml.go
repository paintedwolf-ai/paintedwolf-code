package syntaxhealth

import (
	"bytes"

	"github.com/odvcencio/gotreesitter"
)

// yamlStructuralFaults finds text that the grammar lost: it turns a recovered
// document into apparently clean plain scalars. A scalar's only value must
// account for all of its text.
func yamlStructuralFaults(root *gotreesitter.Node, language *gotreesitter.Language, src []byte) []fault {
	var out []fault
	gotreesitter.Walk(root, func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		if node == nil || node.Type(language) != "plain_scalar" || node.NamedChildCount() != 1 {
			return gotreesitter.WalkContinue
		}
		value := node.NamedChild(0)
		start, end := int(node.StartByte()), int(node.EndByte())
		valueStart, valueEnd := int(value.StartByte()), int(value.EndByte())
		if start > valueStart || valueStart > valueEnd || valueEnd > end || end > len(src) ||
			len(bytes.TrimSpace(src[start:valueStart])) != 0 || len(bytes.TrimSpace(src[valueEnd:end])) != 0 {
			out = append(out, fault{node: node, start: start, end: min(end, len(src)), kind: DiagnosticError})
		}
		return gotreesitter.WalkContinue
	})
	return out
}
