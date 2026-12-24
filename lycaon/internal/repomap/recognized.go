package repomap

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions of a file with a parse error count. One
// counts when its own name and parameters are whole. An error around it says
// nothing about it: one missing brace can put a whole file inside an error. Nor
// does an error before its name, where a grammar may not know a modifier or a
// macro. An error in its body takes away only what the error node holds.
func recognized(m gotreesitter.QueryMatch, w *treeWalk) bool {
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
	return !brokenBetween(name, definition) && !signatureBroken(definition, name, w)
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

// signatureBroken looks from the name to the last parameter list before the
// body. Without one, only a skipped word directly after the name counts: that
// word can be the name. Skipped punctuation stands behind a whole name.
func signatureBroken(definition, name *gotreesitter.Node, w *treeWalk) bool {
	end := definition.EndByte()
	if start, _, ok := findBodySpan(w, definition); ok {
		end = uint32(start) //nolint:gosec // the start of a node is a uint32
	}
	var header []*gotreesitter.Node
	last := -1
	for node := name; node != nil && node != definition; node = node.Parent() {
		for next := range w.after(node) {
			if next.StartByte() >= end {
				break
			}
			if isParameters(next, w) {
				last = len(header)
			}
			header = append(header, next)
		}
	}
	if last < 0 {
		return len(header) > 0 && header[0].IsError() && isWordByte(w.src[header[0].StartByte()])
	}
	return slices.ContainsFunc(header[:last+1], func(node *gotreesitter.Node) bool {
		return unreadable(node) || isParameters(node, w) && holdsUnreadable(node, w)
	})
}

func isWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b|0x20 >= 'a' && b|0x20 <= 'z' || b >= utf8.RuneSelf
}

func isParameters(node *gotreesitter.Node, w *treeWalk) bool {
	return strings.Contains(node.Type(w.lang), "parameter")
}

// unreadable reports skipped text or a missing token. A missing named node is an
// optional part that the grammar expected, as in an empty parameter list.
func unreadable(node *gotreesitter.Node) bool {
	return node.IsError() || node.IsMissing() && !node.IsNamed()
}

func holdsUnreadable(node *gotreesitter.Node, w *treeWalk) bool {
	if !node.HasErrorOrMissing() {
		return false
	}
	for child := range w.children(node) {
		if unreadable(child) || holdsUnreadable(child, w) {
			return true
		}
	}
	return false
}
