// Package sourceparse projects the host parser's live analysis trees into graph facts.
package sourceparse

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	ts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

type Parser struct{}

func New() *Parser { return &Parser{} }

func (p *Parser) Version() string {
	return fmt.Sprintf("analysis/comments/%d", config.SourceGeneration())
}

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

// PrepareParsers loads one-time per-process grammar state for the distinct
// languages of files that are about to be parsed, checking ctx between parsers.
func (p *Parser) PrepareParsers(ctx context.Context, files []graph.File) error {
	return p.prepareGrammars(ctx, files, repomap.PrepareGrammar)
}

func (p *Parser) prepareGrammars(ctx context.Context, files []graph.File, prepare func(grammars.LangEntry)) error {
	seen := make(map[string]struct{})
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, ok := seen[f.Lang]; ok {
			continue
		}
		entry, err := grammarFor(f, nil)
		if err != nil {
			continue
		}
		seen[f.Lang] = struct{}{}
		prepare(*entry)
	}
	return ctx.Err()
}

func (p *Parser) Parse(ctx context.Context, f graph.File, src []byte) (graph.Syntax, error) {
	return p.parse(ctx, f, src, nil)
}

// parse uses held, a parse of the whole file that the caller releases, or
// reads src itself when it is nil.
func (p *Parser) parse(ctx context.Context, f graph.File, src []byte, held *repomap.Document) (graph.Syntax, error) {
	entry, err := grammarFor(f, src)
	if err != nil {
		return graph.Syntax{}, err
	}
	ctx = p.Scope(ctx)
	if f.Lang != "vue" {
		return p.project(ctx, *entry, src, 0, held, nil)
	}
	var listed []repomap.EmbeddedRegion
	r, err := p.project(ctx, *entry, src, 0, held, func(tree *ts.Tree) { listed = repomap.EmbeddedRegions(ctx, f.Lang, tree, src) })
	if err != nil {
		return graph.Syntax{}, err
	}
	return p.regions(ctx, src, r, listed, held)
}

// Scope coalesces overlapping parses for readers sharing an authorized scope.
func (p *Parser) Scope(ctx context.Context) context.Context {
	if repomap.WithinAnalysisScope(ctx) {
		return ctx
	}
	return p.FreshScope(ctx)
}

// FreshScope starts an independent acquisition for a new authorized generation.
func (p *Parser) FreshScope(ctx context.Context) context.Context {
	return repomap.WithAnalysisScope(ctx, p.Version())
}

func (p *Parser) project(ctx context.Context, entry grammars.LangEntry, src []byte, base int, held *repomap.Document, inspect func(*ts.Tree)) (graph.Syntax, error) {
	var out graph.Syntax
	visit := func(tree *ts.Tree, facts repomap.TreeFacts) error {
		if inspect != nil {
			inspect(tree)
		}
		return projectTree(ctx, &out, entry.Name, src, tree, facts, base)
	}
	var err error
	if held != nil && held.Tree.Language() == entry.Language() {
		err = repomap.VisitTree(entry.Name, held.Tree, repomap.TreeFacts{Definitions: held.Definitions, FaultLine: held.FaultLine, Health: held.Health}, visit)
	} else {
		err = repomap.BorrowFacts(ctx, entry, src, visit)
	}
	if err != nil {
		return graph.Syntax{}, err
	}
	return out, nil
}

func projectTree(ctx context.Context, out *graph.Syntax, name string, src []byte, tree *ts.Tree, facts repomap.TreeFacts, base int) error {
	root := tree.RootNode()
	if root == nil {
		return graph.ErrSyntax
	}
	health := facts.Health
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
	if err := walk(ctx, out, tree, len(src), name == "go" || name == "python", base); err != nil {
		return err
	}
	out.Declarations = make([]graph.Declaration, 0, len(facts.Definitions))
	for _, d := range facts.Definitions {
		out.Declarations = append(out.Declarations, graph.Declaration{Name: d.Name, Kind: d.Kind, Start: d.StartByte, End: d.EndByte})
	}
	return ctx.Err()
}

// Keep stack growth proportional to depth, even for very wide lists. A tree of
// corrected text can end behind the length of the file.
func walk(ctx context.Context, out *graph.Syntax, tree *ts.Tree, length int, comments bool, base int) error {
	root, lang, src := tree.RootNode(), tree.Language(), tree.Source()
	// A cursor over a hidden rule has the graph node above it and its depth.
	type cursor struct {
		n                *ts.Node
		next, idx, depth int
	}
	faulty := root.HasErrorOrMissing()
	add := func(n *ts.Node, field string, parent, depth int) cursor {
		pt := n.StartPoint()
		kind := n.Type(lang)
		idx := len(out.Nodes)
		out.Nodes = append(out.Nodes, graph.Node{Kind: kind, Field: field, Parent: parent,
			Start: int(n.StartByte()), End: min(int(n.EndByte()), length), Line: int(pt.Row) + 1, Column: int(pt.Column) + 1,
			DefaultExport: kind == "export_statement" && hasDirectToken(n, lang, "default")})
		if faulty {
			out.Nodes[idx].Damage = repomap.DamageOf(n, lang, src)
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
func hasDirectToken(n *ts.Node, lang *ts.Language, token string) bool {
	for i := range n.ChildCount() {
		child := n.Child(i)
		if child != nil && !child.IsNamed() && !child.IsExtra() && child.Type(lang) == token {
			return true
		}
	}
	return false
}
