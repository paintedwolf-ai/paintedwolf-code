package repomap

import (
	"context"
	"iter"

	"github.com/odvcencio/gotreesitter"
)

// treeWalk reads one tree for one request. Every loop over nodes goes through
// it: NamedChild and NamedChildCount count from the first child on each call,
// so an indexed loop over a long list takes the square of its length.
type treeWalk struct {
	name  string // registered grammar name
	lang  *gotreesitter.Language
	src   []byte
	ended func() bool
	// visits counts the nodes that a loop looked at.
	visits      int
	definitions map[*gotreesitter.Node]*definitionFacts
}

func newTreeWalk(ctx context.Context, name string, tree *gotreesitter.Tree, src []byte) *treeWalk {
	return &treeWalk{name: name, lang: tree.Language(), src: src, ended: func() bool { return ctx.Err() != nil }}
}

// children yields each child once, and stops when the request has ended.
func (w *treeWalk) children(node *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		for _, child := range node.Children() {
			if w.ended() {
				return
			}
			w.visits++
			if child != nil && !yield(child) {
				return
			}
		}
	}
}

func (w *treeWalk) named(node *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		for child := range w.children(node) {
			if child.IsNamed() && !yield(child) {
				return
			}
		}
	}
}

// after yields the siblings behind a node.
func (w *treeWalk) after(node *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		for sibling := node.NextSibling(); sibling != nil && !w.ended(); sibling = sibling.NextSibling() {
			if w.visits++; !yield(sibling) {
				return
			}
		}
	}
}
