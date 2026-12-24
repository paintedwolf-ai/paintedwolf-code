package repomap

import (
	"bytes"
	"slices"
	"strings"
	"unicode"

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
// body. A skipped word directly behind them, or behind a name without them,
// makes the text something else than the grammar found. Before a known body it
// can only be a macro. Skipped punctuation takes nothing away.
func signatureBroken(definition, name *gotreesitter.Node, w *treeWalk) bool {
	end := definition.EndByte()
	start, _, hasBody := findBodySpan(w, definition)
	if hasBody {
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
	if last >= 0 && endsEarly(header[last+1:], w) {
		return true
	}
	behind := last + 1
	for last >= 0 && behind < len(header) && header[behind].Type(w.lang) == ")" {
		behind++
	}
	if behind < len(header) && (last < 0 || !hasBody) && header[behind].IsError() && holdsWord(header[behind], w) {
		return true
	}
	return slices.ContainsFunc(header[:last+1], func(node *gotreesitter.Node) bool {
		return unreadable(node) || isParameters(node, w) && listBroken(node, w)
	})
}

// endsEarly reports skipped text that ends a statement or opens a block before
// the header is over, as before the colon of a Jsonnet field.
func endsEarly(header []*gotreesitter.Node, w *treeWalk) bool {
	at := slices.IndexFunc(header, func(node *gotreesitter.Node) bool {
		return node.IsError() && bytes.ContainsAny(w.src[node.StartByte():node.EndByte()], ";{")
	})
	return at >= 0 && slices.ContainsFunc(header[at:], func(node *gotreesitter.Node) bool {
		return !node.IsNamed() && !node.IsError() && node.Type(w.lang) != ")"
	})
}

func holdsWord(node *gotreesitter.Node, w *treeWalk) bool {
	return bytes.ContainsFunc(w.src[node.StartByte():node.EndByte()], isWordRune)
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isParameters excludes the columns of an SQL table, which are its content.
// Jsonnet calls its list params.
func isParameters(node *gotreesitter.Node, w *treeWalk) bool {
	kind := node.Type(w.lang)
	return kind == "params" || kind != "table_parameters" && strings.Contains(kind, "parameter")
}

// unreadable reports skipped text or a missing token. A missing named node is an
// optional part that the grammar expected, as in an empty parameter list.
func unreadable(node *gotreesitter.Node) bool {
	return node.IsError() || node.IsMissing() && !node.IsNamed()
}

// listBroken reports a parameter list whose extent is in doubt. A skipped sign
// inside one parameter leaves the list closed, such as the & of a C++ reference
// in a header that is read as C.
func listBroken(list *gotreesitter.Node, w *treeWalk) bool {
	if !list.HasErrorOrMissing() {
		return false
	}
	for child := range w.children(list) {
		if unreadable(child) || parameterBroken(child, w) {
			return true
		}
	}
	return false
}

func parameterBroken(node *gotreesitter.Node, w *treeWalk) bool {
	if !node.HasErrorOrMissing() {
		return false
	}
	for child := range w.children(node) {
		if child.IsError() && !holdsWord(child, w) {
			continue
		}
		if unreadable(child) || parameterBroken(child, w) {
			return true
		}
	}
	return false
}
