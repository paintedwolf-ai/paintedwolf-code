package repomap

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions and calls of a file with a parse error count.
// Recovery can assemble a declaration from unrelated text, so its name must
// stand outside every error node and nothing may be wrong in its header. An
// error in its body takes away only what the error node holds. A call counts
// when it and its name stand outside every error and none separates them; an
// error in its receiver or arguments leaves it a call.
func recognized(m gotreesitter.QueryMatch, lang *gotreesitter.Language) bool {
	var definition, reference, name *gotreesitter.Node
	for _, c := range m.Captures {
		switch {
		case c.Name == "name":
			name = c.Node
		case strings.HasPrefix(c.Name, "definition."):
			definition = c.Node
		case strings.HasPrefix(c.Name, "reference."):
			reference = c.Node
		}
	}
	if definition == nil {
		if name == nil {
			name = reference
		}
		return !insideError(name) && !insideError(reference) && !holdsError(reference) && !holdsError(name.Parent())
	}
	if name == nil {
		name = definition
	}
	return !insideError(name) && !insideError(definition) && !headerBroken(definition, name, lang)
}

// holdsError reports an error directly in a node.
func holdsError(node *gotreesitter.Node) bool {
	if node == nil {
		return false
	}
	for i := range node.ChildCount() {
		if child := node.Child(i); child != nil && child.IsError() {
			return true
		}
	}
	return false
}

func insideError(node *gotreesitter.Node) bool {
	for ; node != nil; node = node.Parent() {
		if node.IsError() || node.IsMissing() {
			return true
		}
	}
	return false
}

// headerBroken looks from the definition's start to its body, or to the end
// of its name where the grammar marks no body.
func headerBroken(definition, name *gotreesitter.Node, lang *gotreesitter.Language) bool {
	body := definition.ChildByFieldName("body", lang)
	end := name.EndByte()
	if body != nil {
		end = body.StartByte()
	}
	var broken func(node *gotreesitter.Node) bool
	broken = func(node *gotreesitter.Node) bool {
		for i := range node.ChildCount() {
			child := node.Child(i)
			if child == nil || child == body {
				continue
			}
			if child.StartByte() > end {
				break
			}
			// A missing token has no width, so one directly before the body
			// starts where the header ends.
			fault := child.IsError() || child.IsMissing()
			before := child.StartByte() < end || body != nil && child.IsMissing()
			if fault && before || broken(child) {
				return true
			}
		}
		return false
	}
	return broken(definition)
}
