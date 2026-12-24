package repomap

import (
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions of a file with a parse error count. One
// counts when nothing is wrong from its start to its body. An error around it
// says nothing about it: one missing brace can put a whole file inside an
// error. An error in its body takes away only what the error node holds.
func recognized(m gotreesitter.QueryMatch, lang *gotreesitter.Language) bool {
	var definition, name *gotreesitter.Node
	for _, c := range m.Captures {
		switch {
		case c.Name == "name":
			name = c.Node
		case strings.HasPrefix(c.Name, "definition."):
			definition = c.Node
		}
	}
	if definition == nil {
		return true
	}
	if name == nil {
		name = definition
	}
	return !brokenBetween(name, definition) && !headerBroken(definition, name, lang)
}

// brokenBetween reports a fault on the way from a name up to its definition.
func brokenBetween(name, definition *gotreesitter.Node) bool {
	for node := name; node != nil; node = node.Parent() {
		if node.IsError() || node.IsMissing() {
			return true
		}
		if node.StartByte() <= definition.StartByte() && node.EndByte() >= definition.EndByte() {
			return false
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
