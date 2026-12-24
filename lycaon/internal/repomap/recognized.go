package repomap

import (
	"iter"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions and calls of a file with a parse error
// count. One counts when its own header is whole. An error around it says
// nothing about it: one missing brace can put a whole file inside an error. An
// error in a body takes away only what the error node holds.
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
		return !fault(definition) && !headerBroken(definition, name, lang)
	case reference != nil:
		if name == nil {
			name = reference
		}
		return callform.Counts(func(yield func(callform.Damage) bool) {
			for node := range upTo(name, reference) {
				if !yield(DamageOf(node, lang)) {
					return
				}
			}
			yield(DamageOf(reference, lang))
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
func DamageOf(node *gotreesitter.Node, lang *gotreesitter.Language) callform.Damage {
	var damage callform.Damage
	if fault(node) {
		damage = callform.Lost
	}
	if !node.HasErrorOrMissing() {
		return damage
	}
	last := node.ChildCount() - 1
	for i := range node.ChildCount() {
		if child := node.Child(i); child != nil && (child.IsError() || child.IsMissing() && (child.IsNamed() || i < last)) {
			damage |= callform.Split
			break
		}
	}
	name := node.ChildByFieldName("name", lang)
	if name == nil {
		name = node
	}
	_, _, hasBody := findBodySpan(lang.Name, lang, node)
	if (hasBody || parameters(node, lang) != nil) && headerBroken(node, name, lang) {
		damage |= callform.Header
	}
	return damage
}

func fault(node *gotreesitter.Node) bool { return node.IsError() || node.IsMissing() }

// parameters is the last child that declares parameters. Swift has no list
// around them.
func parameters(node *gotreesitter.Node, lang *gotreesitter.Language) *gotreesitter.Node {
	for i := node.ChildCount() - 1; i >= 0; i-- {
		if child := node.Child(i); child != nil && strings.Contains(child.Type(lang), "parameter") {
			return child
		}
	}
	return nil
}

// headerBroken looks from the definition's start to its body. Where no body is
// known, the header ends with the parameters or the name.
func headerBroken(definition, name *gotreesitter.Node, lang *gotreesitter.Language) bool {
	end := int(name.EndByte())
	start, _, hasBody := findBodySpan(lang.Name, lang, definition)
	if hasBody {
		end = start
	} else if list := parameters(definition, lang); list != nil {
		end = max(end, int(list.EndByte()))
	}
	var broken func(node *gotreesitter.Node) bool
	broken = func(node *gotreesitter.Node) bool {
		for i := range node.ChildCount() {
			child := node.Child(i)
			if child == nil {
				continue
			}
			start := int(child.StartByte())
			if start > end {
				break
			}
			// A missing token has no width, so one directly before the body
			// or at the end of the parameters starts where the header ends.
			before := start < end || child.IsMissing() && (hasBody || node != definition)
			if before && (fault(child) || broken(child)) {
				return true
			}
		}
		return false
	}
	return broken(definition)
}
