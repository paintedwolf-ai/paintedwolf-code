package repomap

import (
	"iter"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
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

// upTo walks from a name to the last node that does not hold the whole
// declaration or call. The name can stand beside its call.
func upTo(name, whole *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		for n := name; n != nil && (n.StartByte() > whole.StartByte() || n.EndByte() < whole.EndByte()); n = n.Parent() {
			if !yield(n) {
				return
			}
		}
	}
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
	if (node.ChildByFieldName("body", lang) != nil || parameters(node, lang) != nil) && headerBroken(node, name, lang) {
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

// headerBroken looks from the definition's start to its body. Where the grammar
// marks no body, the header ends with the parameters or the name.
func headerBroken(definition, name *gotreesitter.Node, lang *gotreesitter.Language) bool {
	body := definition.ChildByFieldName("body", lang)
	end := name.EndByte()
	if body != nil {
		end = body.StartByte()
	} else if list := parameters(definition, lang); list != nil {
		end = max(end, list.EndByte())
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
			// or at the end of the parameters starts where the header ends.
			before := child.StartByte() < end || child.IsMissing() && (body != nil || node != definition)
			if fault(child) && before || broken(child) {
				return true
			}
		}
		return false
	}
	return broken(definition)
}
