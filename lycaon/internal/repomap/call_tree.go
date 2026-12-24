package repomap

import (
	"github.com/lycaon/lycaon/internal/callform"
	"github.com/odvcencio/gotreesitter"
)

// callTree gives callform the shape of a parsed file.
type callTree struct {
	name  string
	src   []byte
	nodes []callNode
	sites map[[2]uint32]int
}

type callNode struct {
	kind                      string
	start, end                uint32
	parent, first, next, last int
}

// newCallTree is nil for a grammar whose call nodes are all calls.
func newCallTree(name string, lang *gotreesitter.Language, tree *gotreesitter.Tree, src []byte) *callTree {
	if lang == nil || tree == nil || !callform.Judges(name) {
		return nil
	}
	t := &callTree{name: name, src: src, sites: map[[2]uint32]int{}}
	t.add(tree.RootNode(), lang, -1)
	return t
}

func (t *callTree) add(n *gotreesitter.Node, lang *gotreesitter.Language, parent int) {
	switch PlaceOf(n, lang) {
	case Leave:
		return
	case Open:
		for k := range n.ChildCount() {
			t.add(n.Child(k), lang, parent)
		}
		return
	case Take:
	}
	i := len(t.nodes)
	t.nodes = append(t.nodes, callNode{kind: n.Type(lang), start: n.StartByte(), end: n.EndByte(), parent: parent})
	if parent >= 0 {
		p := &t.nodes[parent]
		if p.last == 0 {
			p.first = i
		} else {
			t.nodes[p.last].next = i
		}
		p.last = i
	}
	switch t.nodes[i].kind {
	case "list", "list_lit", "call", "call_expression", "new_expression", "command", "application_expression":
		t.sites[[2]uint32{n.StartByte(), n.EndByte()}] = i
	default:
	}
	for k := range n.ChildCount() {
		t.add(n.Child(k), lang, i)
	}
}

func (t *callTree) isCall(at gotreesitter.Range) bool {
	if t == nil {
		return true
	}
	i, ok := t.sites[[2]uint32{at.StartByte, at.EndByte}]
	return !ok || callform.IsCall(t.name, t, i)
}

func (t *callTree) Kind(i int) string { return t.nodes[i].kind }
func (t *callTree) Parent(i int) int  { return t.nodes[i].parent }
func (t *callTree) First(i int) int   { return t.nodes[i].first }
func (t *callTree) Next(i int) int    { return t.nodes[i].next }
func (t *callTree) Text(i int) string { return string(t.src[t.nodes[i].start:t.nodes[i].end]) }
