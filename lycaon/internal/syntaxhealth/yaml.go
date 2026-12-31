package syntaxhealth

import (
	"bytes"
	"context"

	"github.com/odvcencio/gotreesitter"
)

// yamlStructuralFaults finds text that the grammar lost: it turns a recovered
// document into apparently clean plain scalars. A scalar's only value must
// account for all of its text.
func yamlStructuralFaults(ctx context.Context, root *gotreesitter.Node, language *gotreesitter.Language, src []byte) []fault {
	var out []fault
	eachNode(ctx, root, func(node *gotreesitter.Node) {
		if node.Type(language) != "plain_scalar" || node.NamedChildCount() != 1 {
			return
		}
		value, item := node.NamedChild(0), faultAt(node, DiagnosticError)
		valueStart, valueEnd := int(value.StartByte()), int(value.EndByte())
		if item.start > valueStart || valueStart > valueEnd || valueEnd > item.end || item.end > len(src) ||
			len(bytes.TrimSpace(src[item.start:valueStart])) != 0 || len(bytes.TrimSpace(src[valueEnd:item.end])) != 0 {
			item.end = min(item.end, len(src))
			out = append(out, item)
		}
	})
	return out
}
