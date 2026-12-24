// Package sourceparse projects the host parser's live analysis trees into graph facts.
package sourceparse

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	ts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type Parser struct {
	parses atomic.Uint64
}

func New() *Parser { return &Parser{} }

func (p *Parser) Version() string {
	return fmt.Sprintf("analysis/comments/%d", config.SourceGeneration())
}

func (p *Parser) ParseCount() uint64 { return p.parses.Load() }

func grammarFor(f graph.File, src []byte) (*grammars.LangEntry, error) {
	if len(src) > graph.MaxFileBytes {
		return nil, graph.ErrLimit
	}
	entry := filekind.SupportedGrammar(f.Lang)
	if entry == nil {
		return nil, errors.New("unavailable grammar")
	}
	return entry, nil
}

func (p *Parser) Parse(ctx context.Context, f graph.File, src []byte) (graph.Syntax, error) {
	return p.parse(ctx, f, src, nil)
}

// heldTree is a parse of the whole file that somebody else releases.
type heldTree struct {
	tree        *ts.Tree
	definitions []repomap.DefinitionSpan
}

func (p *Parser) parse(ctx context.Context, f graph.File, src []byte, held *heldTree) (graph.Syntax, error) {
	entry, err := grammarFor(f, src)
	if err != nil {
		return graph.Syntax{}, err
	}
	ctx = p.Scope(ctx)
	if f.Lang != "vue" {
		return p.project(ctx, *entry, src, 0, held, nil)
	}
	var listed []repomap.EmbeddedRegion
	r, err := p.project(ctx, *entry, src, 0, held, func(tree *ts.Tree) { listed = repomap.EmbeddedRegions(f.Lang, tree) })
	if err != nil {
		return graph.Syntax{}, err
	}
	return p.regions(ctx, src, r, listed)
}

// Scope coalesces overlapping parses for readers sharing an authorized scope.
func (p *Parser) Scope(ctx context.Context) context.Context {
	if repomap.WithinAnalysisScope(ctx) {
		return ctx
	}
	return p.FreshScope(ctx)
}

type observerKey struct{ parser *Parser }

// FreshScope starts an independent acquisition for a new authorized generation.
func (p *Parser) FreshScope(ctx context.Context) context.Context {
	if ctx.Value(observerKey{p}) == nil {
		ctx = tsparse.WithParseObserver(ctx, func(*ts.Language, []byte) { p.parses.Add(1) })
		ctx = context.WithValue(ctx, observerKey{p}, true)
	}
	return repomap.WithAnalysisScope(ctx, p.Version())
}

func (p *Parser) project(ctx context.Context, entry grammars.LangEntry, src []byte, base int, held *heldTree, inspect func(*ts.Tree)) (graph.Syntax, error) {
	var out graph.Syntax
	visit := func(tree *ts.Tree, facts repomap.TreeFacts) error {
		if inspect != nil {
			inspect(tree)
		}
		return projectTree(ctx, &out, entry.Name, tree, facts, base)
	}
	var err error
	if held != nil && held.tree.Language() == entry.Language() {
		err = repomap.VisitTree(entry.Name, held.tree, repomap.TreeFacts{Definitions: held.definitions}, visit)
	} else {
		err = repomap.BorrowFacts(ctx, entry, src, repomap.DefinitionFacts, visit)
	}
	if err != nil {
		return graph.Syntax{}, err
	}
	return out, nil
}

func projectTree(ctx context.Context, out *graph.Syntax, name string, tree *ts.Tree, facts repomap.TreeFacts, base int) error {
	root := tree.RootNode()
	if root == nil {
		return graph.ErrSyntax
	}
	lang, src := tree.Language(), tree.Source()
	health := syntaxhealth.AnalyzeWithTree(ctx, name, "", src, tsparse.Analysis, tree)
	out.Malformed = health.Status != syntaxhealth.StatusClean
	switch {
	case health.DiagnosticsTruncated || out.Malformed && len(health.Diagnostics) == 0:
		out.Unread = [][2]int{{0, len(src)}}
	default:
		for _, d := range health.Diagnostics {
			if start, end := max(d.StartByte, 0), min(d.EndByte, len(src)); start < end {
				out.Unread = append(out.Unread, [2]int{start, end})
			}
		}
	}
	base += len(facts.Definitions)
	if err := graph.AdmitSyntax(ctx, base+1); err != nil {
		return err
	}
	if err := walk(ctx, out, root, lang, name == "go" || name == "python", base); err != nil {
		return err
	}
	out.Declarations = make([]graph.Declaration, 0, len(facts.Definitions))
	for _, d := range facts.Definitions {
		out.Declarations = append(out.Declarations, graph.Declaration{Name: d.Name, Kind: d.Kind, Start: d.StartByte, End: d.EndByte})
	}
	return ctx.Err()
}

// Keep stack growth proportional to depth, even for very wide lists.
func walk(ctx context.Context, out *graph.Syntax, root *ts.Node, lang *ts.Language, comments bool, base int) error {
	// A cursor over a hidden rule has the graph node above it and its depth.
	type cursor struct {
		n                *ts.Node
		next, idx, depth int
	}
	faulty := root.HasErrorOrMissing()
	add := func(n *ts.Node, field string, parent, depth int) cursor {
		pt := n.StartPoint()
		idx := len(out.Nodes)
		out.Nodes = append(out.Nodes, graph.Node{Kind: n.Type(lang), Field: field, Parent: parent,
			Start: int(n.StartByte()), End: int(n.EndByte()), Line: int(pt.Row) + 1, Column: int(pt.Column) + 1})
		if faulty {
			out.Nodes[idx].Damage = repomap.DamageOf(n, lang)
		}
		return cursor{n: n, idx: idx, depth: depth}
	}
	stack := []cursor{add(root, "", -1, 1)}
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
		if child == nil {
			continue
		}
		if comments && child.Type(lang) == "comment" {
			if len(out.Comments) == cap(out.Comments) {
				size := len(out.Comments) + max(8, len(out.Comments)/2)
				if err := graph.AdmitSyntax(ctx, base+cap(out.Nodes)+size); err != nil {
					return err
				}
				grown := make([]graph.CommentSpan, len(out.Comments), size)
				copy(grown, out.Comments)
				out.Comments = grown
			}
			at := child.StartPoint()
			out.Comments = append(out.Comments, graph.CommentSpan{Start: int(child.StartByte()), End: int(child.EndByte()), Line: int(at.Row) + 1, Column: int(at.Column) + 1})
		}
		place := repomap.PlaceOf(child, lang)
		if place == repomap.Leave {
			continue
		}
		if place == repomap.Open {
			stack = append(stack, cursor{n: child, idx: top.idx, depth: top.depth})
			continue
		}
		if len(out.Nodes) >= graph.MaxNodes || top.depth >= 1024 {
			return graph.ErrLimit
		}
		if len(out.Nodes) == cap(out.Nodes) {
			next := min(graph.MaxNodes, len(out.Nodes)+max(256, len(out.Nodes)/3))
			if err := graph.AdmitSyntax(ctx, base+next+cap(out.Comments)); err != nil {
				return err
			}
			grown := make([]graph.Node, len(out.Nodes), next)
			copy(grown, out.Nodes)
			out.Nodes = grown
		}
		stack = append(stack, add(child, top.n.FieldNameForChild(i, lang), top.idx, top.depth+1))
	}
	return nil
}
