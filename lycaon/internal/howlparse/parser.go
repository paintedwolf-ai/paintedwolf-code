// Package howlparse projects the host parser's live analysis trees into graph facts.
package howlparse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/howl/graph"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/tsparse"
	ts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type Parser struct {
	tags   repomap.LiveTags
	parses atomic.Uint64
}

func New() *Parser { return &Parser{} }

func (p *Parser) Version() string {
	return fmt.Sprintf("analysis/comments/%d", config.SourceGeneration())
}

func (p *Parser) ParseCount() uint64 { return p.parses.Load() }

func (p *Parser) Parse(ctx context.Context, f graph.File, src []byte) (graph.Syntax, error) {
	if len(src) > graph.MaxFileBytes {
		return graph.Syntax{}, graph.ErrLimit
	}
	entry := filekind.GrammarForPath(f.Path)
	if entry == nil || entry.Name != f.Lang || filekind.LanguageForPath(f.Path) != f.Lang {
		return graph.Syntax{}, errors.New("unavailable grammar")
	}
	r, err := p.shared(ctx, *entry, src)
	if err == nil && f.Lang == "vue" {
		return p.regions(ctx, src, r.syntax)
	}
	return r.syntax, err
}
func (p *Parser) project(ctx context.Context, entry grammars.LangEntry, src []byte) (out projection, err error) {
	defer func() {
		if recover() != nil {
			out = projection{}
			err = errors.New("syntax projection failed")
		}
	}()
	lang := entry.Language()
	ctx = tsparse.WithParseObserver(ctx, func(*ts.Language, []byte) { p.parses.Add(1) })
	tree, err := tsparse.Parse(ctx, lang, src, tsparse.Analysis)
	if err != nil {
		return out, err
	}
	defer tree.Release()
	root := tree.RootNode()
	if root == nil {
		return out, graph.ErrSyntax
	}
	out.syntax.Malformed = root.HasErrorOrMissing()
	if entry.Name == "cairo" && out.syntax.Malformed && publicModifier(root, src, lang) {
		out.syntax.Malformed = false
		out.syntax.RecoveredPublic = true
	}
	if err := walk(ctx, &out.syntax, root, lang, entry.Name == "go" || entry.Name == "python"); err != nil {
		return projection{}, err
	}
	if entry.Name == "yaml" && yamlLostScalar(out.syntax.Nodes, src) {
		out.syntax.Malformed = true
	}
	out.tags, out.hasTagger, err = p.tags.Extract(entry, tree)
	if err != nil {
		return projection{}, err
	}
	for _, s := range p.tags.Definitions(out.tags) {
		out.syntax.Declarations = append(out.syntax.Declarations, graph.Declaration{Name: s.Name, Kind: s.Kind, Start: s.StartByte, End: s.EndByte})
	}
	return out, ctx.Err()
}

// Keep stack growth proportional to depth, even for very wide lists.
func walk(ctx context.Context, out *graph.Syntax, root *ts.Node, lang *ts.Language, comments bool) error {
	type cursor struct {
		n         *ts.Node
		next, idx int
	}
	add := func(n *ts.Node, field string, parent int) cursor {
		pt := n.StartPoint()
		idx := len(out.Nodes)
		out.Nodes = append(out.Nodes, graph.Node{Kind: n.Type(lang), Field: field, Parent: parent,
			Start: int(n.StartByte()), End: int(n.EndByte()), Line: int(pt.Row) + 1, Column: int(pt.Column) + 1})
		return cursor{n: n, idx: idx}
	}
	stack := []cursor{add(root, "", -1)}
	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		top := &stack[len(stack)-1]
		if top.next >= top.n.ChildCount() {
			stack = stack[:len(stack)-1]
			continue
		}
		i := top.next
		top.next++
		child := top.n.Child(i)
		if child == nil || !child.IsNamed() {
			continue
		}
		if comments && child.Type(lang) == "comment" {
			if len(out.Comments) == cap(out.Comments) {
				size := len(out.Comments) + max(8, len(out.Comments)/2)
				if err := graph.AdmitSyntax(ctx, cap(out.Nodes)+size); err != nil {
					return err
				}
				grown := make([]graph.CommentSpan, len(out.Comments), size)
				copy(grown, out.Comments)
				out.Comments = grown
			}
			at := child.StartPoint()
			out.Comments = append(out.Comments, graph.CommentSpan{Start: int(child.StartByte()), End: int(child.EndByte()), Line: int(at.Row) + 1, Column: int(at.Column) + 1})
		}
		if child.IsExtra() {
			continue
		}
		if len(out.Nodes) >= graph.MaxNodes || len(stack) >= 1024 {
			return graph.ErrLimit
		}
		if len(out.Nodes) == cap(out.Nodes) {
			next := min(graph.MaxNodes, len(out.Nodes)+max(256, len(out.Nodes)/3))
			if err := graph.AdmitSyntax(ctx, next+cap(out.Comments)); err != nil {
				return err
			}
			grown := make([]graph.Node, len(out.Nodes), next)
			copy(grown, out.Nodes)
			out.Nodes = grown
		}
		stack = append(stack, add(child, top.n.FieldNameForChild(i, lang), top.idx))
	}
	return nil
}

// The pinned Cairo grammar reports a leading pub token as a separate ERROR.
// Accept only that precise tree shape, preserving incomplete evidence and
// never recovering a malformed function, inline module or restricted export.
func publicModifier(root *ts.Node, src []byte, lang *ts.Language) bool {
	if root.ChildCount() != 2 {
		return false
	}
	modifier, file := root.Child(0), root.Child(1)
	if modifier == nil || file == nil || !modifier.IsError() || !modifier.IsExtra() || modifier.ChildCount() != 1 || file.Type(lang) != "cairo_1_file" || file.HasErrorOrMissing() || file.ChildCount() == 0 {
		return false
	}
	child := modifier.Child(0)
	function := file.Child(0)
	if child == nil || function == nil || child.Type(lang) != "identifier" || function.Type(lang) != "function_definition" {
		return false
	}
	if modifier.StartByte() > modifier.EndByte() || modifier.EndByte() > function.StartByte() || int(function.StartByte()) > len(src) {
		return false
	}
	return bytes.Equal(src[modifier.StartByte():modifier.EndByte()], []byte("pub")) && len(bytes.TrimSpace(src[:modifier.StartByte()])) == 0 && len(bytes.TrimSpace(src[modifier.EndByte():function.StartByte()])) == 0
}

// The grammar normalizes recovered documents into apparently clean plain
// scalars. A single terminal must account for the scalar's entire payload.
func yamlLostScalar(nodes []graph.Node, src []byte) bool {
	for i, n := range nodes {
		if n.Kind != "plain_scalar" || i+1 >= len(nodes) || nodes[i+1].Parent != i {
			continue
		}
		terminal := nodes[i+1]
		if i+2 < len(nodes) && nodes[i+2].Parent == i {
			continue
		}
		if n.Start < 0 || n.Start > terminal.Start || terminal.Start > terminal.End || terminal.End > n.End || n.End > len(src) {
			return true
		}
		if len(bytes.TrimSpace(src[n.Start:terminal.Start])) != 0 || len(bytes.TrimSpace(src[terminal.End:n.End])) != 0 {
			return true
		}
	}
	return false
}
