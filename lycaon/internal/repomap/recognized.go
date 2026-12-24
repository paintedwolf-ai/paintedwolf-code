package repomap

import (
	"bytes"
	"iter"
	"slices"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions and calls of a file with a parse error
// count. A definition counts when its own name and parameters are whole. An
// error around it says nothing about it: one missing brace can put a whole file
// inside an error. Nor does an error before its name, where a grammar may not
// know a modifier or a macro. An error in a body takes away only what the error
// node holds.
func recognized(m gotreesitter.QueryMatch, w *treeWalk) bool {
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
	switch {
	case definition != nil:
		if name == nil {
			name = definition
		}
		for node := range upTo(name, definition) {
			if fault(node) {
				return false
			}
		}
		return !fault(definition) && !signatureBroken(definition, name, w)
	case reference != nil:
		if name == nil {
			name = reference
		}
		return callform.Counts(func(yield func(callform.Damage) bool) {
			for node := range upTo(name, reference) {
				if !yield(w.damage(node)) {
					return
				}
			}
			yield(w.damage(reference))
		})
	}
	return true
}

// upTo walks from a name to the last node below the whole declaration or call.
// A name beside its call ends at the first node that holds more than the call.
func upTo(name, whole *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		for n := name; n != nil && n != whole; n = n.Parent() {
			if holds(n, whole) && !holds(whole, n) || !yield(n) {
				return
			}
		}
	}
}

func holds(outer, inner *gotreesitter.Node) bool {
	return outer.StartByte() <= inner.StartByte() && inner.EndByte() <= outer.EndByte()
}

// Place says how a projection of the named syntax takes a node.
type Place uint8

const (
	// Leave is punctuation, a keyword, a comment or skipped blank text.
	Leave Place = iota
	// Take is a node of its own.
	Take
	// Open is a hidden rule of the grammar. Recovery can leave one in the tree
	// with whole statements below it, which belong to the node above.
	Open
)

// PlaceOf decides it for every projection. Recovery marks what it skipped as
// extra, like a comment, and whole calls can stand in it.
func PlaceOf(node *gotreesitter.Node, lang *gotreesitter.Language) Place {
	switch {
	case node == nil:
		return Leave
	case node.IsError():
		return Take
	case node.IsExtra() && (node.ChildCount() == 0 || tsparse.NodeTextKind(node.Type(lang)) == tsparse.TextComment):
		return Leave
	case node.IsNamed():
		return Take
	case node.ChildCount() > 0:
		return Open
	}
	return Leave
}

// DamageOf finds what recovery did to a node.
func DamageOf(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) callform.Damage {
	w := treeWalk{name: lang.Name, lang: lang, src: src, ended: func() bool { return false }}
	return w.damage(node)
}

func (w *treeWalk) damage(node *gotreesitter.Node) callform.Damage {
	var damage callform.Damage
	if fault(node) {
		damage = callform.Lost
	}
	if !node.HasErrorOrMissing() {
		return damage
	}
	last := node.ChildCount() - 1
	i := -1
	for child := range w.children(node) {
		if i++; child.IsError() || child.IsMissing() && (child.IsNamed() || i < last) {
			damage |= callform.Split
			break
		}
	}
	name := node.ChildByFieldName("name", w.lang)
	if name == nil {
		name = node
	}
	if signatureBroken(node, name, w) {
		damage |= callform.Header
	}
	return damage
}

func fault(node *gotreesitter.Node) bool { return node.IsError() || node.IsMissing() }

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
	collect := func(nodes iter.Seq[*gotreesitter.Node]) {
		for next := range nodes {
			if next.StartByte() >= end {
				break
			}
			if isParameters(next, w) {
				last = len(header)
			}
			header = append(header, next)
		}
	}
	if name == definition {
		collect(w.children(definition))
	}
	for node := name; node != nil && node != definition; node = node.Parent() {
		collect(w.after(node))
	}
	if last >= 0 && endsEarly(header[last+1:], w) {
		return true
	}
	behind := last + 1
	for last >= 0 && behind < len(header) && header[behind].Type(w.lang) == ")" {
		behind++
	}
	follows := last >= 0 && !hasBody || last < 0 && name != definition
	if follows && behind < len(header) && header[behind].IsError() && holdsWord(header[behind], w) {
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
