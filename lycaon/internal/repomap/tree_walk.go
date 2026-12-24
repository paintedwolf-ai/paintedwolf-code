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
	visits int
}

func newTreeWalk(ctx context.Context, name string, tree *gotreesitter.Tree) *treeWalk {
	return &treeWalk{name: name, lang: tree.Language(), src: tree.Source(), ended: func() bool { return ctx.Err() != nil }}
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

// firstNamed returns up to limit named children.
func (w *treeWalk) firstNamed(node *gotreesitter.Node, limit int) []*gotreesitter.Node {
	var out []*gotreesitter.Node
	for child := range w.named(node) {
		if out = append(out, child); len(out) == limit {
			break
		}
	}
	return out
}

// before yields the named siblings in front of a node, nearest first.
func (w *treeWalk) before(node *gotreesitter.Node) iter.Seq[*gotreesitter.Node] {
	return func(yield func(*gotreesitter.Node) bool) {
		for sibling := node.PrevSibling(); sibling != nil && !w.ended(); sibling = sibling.PrevSibling() {
			w.visits++
			if sibling.IsNamed() && !yield(sibling) {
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

func (w *treeWalk) nextNamed(node *gotreesitter.Node) *gotreesitter.Node {
	for sibling := range w.after(node) {
		if sibling.IsNamed() {
			return sibling
		}
	}
	return nil
}

type nodeSpan struct{ start, end uint32 }

// bySpan finds the innermost named node of each span, in one walk.
func (w *treeWalk) bySpan(root *gotreesitter.Node) map[nodeSpan]*gotreesitter.Node {
	out := map[nodeSpan]*gotreesitter.Node{}
	var add func(*gotreesitter.Node)
	add = func(node *gotreesitter.Node) {
		if node.IsNamed() {
			out[nodeSpan{node.StartByte(), node.EndByte()}] = node
		}
		for child := range w.children(node) {
			add(child)
		}
	}
	add(root)
	return out
}
