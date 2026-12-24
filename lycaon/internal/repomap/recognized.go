package repomap

import (
	"iter"
	"strings"

	"github.com/lycaon/lycaon/internal/recognition"
	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions and calls of a file with a parse error count.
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
	tagged := definition
	if tagged == nil {
		tagged = reference
	}
	if tagged == nil {
		return true
	}
	if name == nil {
		name = tagged
	}
	if definition == nil {
		return recognition.Call(liveTree{}, reference, name)
	}
	var body **gotreesitter.Node
	if node := definition.ChildByFieldName("body", lang); node != nil {
		body = &node
	}
	return recognition.Definition(liveTree{}, definition, name, body)
}

// liveTree gives recognition the shape of a parse tree.
type liveTree struct{}

func (liveTree) Parent(n *gotreesitter.Node) (*gotreesitter.Node, bool) {
	parent := n.Parent()
	return parent, parent != nil
}

func (liveTree) Children(n *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		for i := range n.ChildCount() {
			if child := n.Child(i); child != nil && !yield(child) {
				return
			}
		}
	}
}

func (liveTree) Fault(n *gotreesitter.Node) recognition.Fault { return FaultOf(n) }

func (liveTree) Span(n *gotreesitter.Node) (start, end int) {
	return int(n.StartByte()), int(n.EndByte())
}

// FaultOf says how the parser recovered at a node.
func FaultOf(n *gotreesitter.Node) recognition.Fault {
	switch {
	case n.IsError():
		return recognition.Error
	case n.IsMissing():
		return recognition.Missing
	}
	return recognition.Whole
}
