package repomap

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions and calls of a file with a parse error
// count. Recovery can assemble a declaration from unrelated text, so its name
// must stand outside every error node and nothing may be wrong in its header.
// An error in its body takes away only what the error node holds.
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
		return !lost(name) && !lost(definition) && !headerBroken(definition, name, lang)
	case reference != nil:
		if name == nil {
			name = reference
		}
		return callform.Counts(slices.Values(way(name, reference, lang)))
	}
	return true
}

// way is the damage of each node from a name up to its call. A name that stands
// beside its call has no node between them.
func way(name, call *gotreesitter.Node, lang *gotreesitter.Language) []callform.Damage {
	above := within(call)
	out := []callform.Damage{DamageOf(call, above, lang)}
	for n := name; n != call; n = n.Parent() {
		if n == nil {
			return []callform.Damage{out[0], DamageOf(name, within(name), lang)}
		}
		out = append(out, DamageOf(n, above, lang))
	}
	return out
}

// DamageOf finds what recovery did to a node, given the damage of its parent.
func DamageOf(node *gotreesitter.Node, parent callform.Damage, lang *gotreesitter.Language) callform.Damage {
	damage := parent & callform.Lost
	if fault(node) {
		damage |= callform.Lost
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

func lost(node *gotreesitter.Node) bool { return within(node) != 0 }

// within is the damage that a node takes from itself and what it stands in.
func within(node *gotreesitter.Node) callform.Damage {
	for ; node != nil; node = node.Parent() {
		if fault(node) {
			return callform.Lost
		}
	}
	return 0
}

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
