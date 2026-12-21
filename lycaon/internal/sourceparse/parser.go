// Package sourceparse projects the host parser's live analysis trees into graph facts.
package sourceparse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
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

var grammarKeywords sync.Map // map[string]map[string]bool

// IsKeyword reports whether name is a literal keyword token declared by the
// active Tree-sitter grammar for lang.
func (p *Parser) IsKeyword(lang, name string) bool {
	if lang == "" || name == "" {
		return false
	}
	if cached, ok := grammarKeywords.Load(lang); ok {
		return cached.(map[string]bool)[name]
	}
	words := map[string]bool{}
	lookup := lang
	if lookup == "vue" {
		lookup = "typescript"
	}
	if entry := grammars.DetectLanguageByName(lookup); entry != nil && entry.Language != nil {
		if tsLang := entry.Language(); tsLang != nil {
			for i, sym := range tsLang.SymbolNames {
				if i >= len(tsLang.SymbolMetadata) {
					break
				}
				meta := tsLang.SymbolMetadata[i]
				if meta.Visible && !meta.Named && isKeywordToken(sym) {
					words[sym] = true
				}
			}
		}
	}
	actual, _ := grammarKeywords.LoadOrStore(lang, words)
	return actual.(map[string]bool)[name]
}

func isKeywordToken(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		isLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
		isDigit := b >= '0' && b <= '9'
		if !isLetter && (i == 0 || !isDigit) {
			return false
		}
	}
	return true
}

func grammarFor(f graph.File, src []byte) (*grammars.LangEntry, error) {
	if len(src) > graph.MaxFileBytes {
		return nil, graph.ErrLimit
	}
	entry := filekind.GrammarForPath(f.Path)
	if entry == nil || entry.Name != f.Lang || filekind.LanguageForPath(f.Path) != f.Lang {
		return nil, errors.New("unavailable grammar")
	}
	return entry, nil
}

func (p *Parser) Parse(ctx context.Context, f graph.File, src []byte) (graph.Syntax, error) {
	entry, err := grammarFor(f, src)
	if err != nil {
		return graph.Syntax{}, err
	}
	ctx = p.Scope(ctx)
	r, err := p.project(ctx, *entry, src, 0)
	if err == nil && f.Lang == "vue" {
		return p.regions(ctx, src, r, nil)
	}
	return r, err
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

func (p *Parser) project(ctx context.Context, entry grammars.LangEntry, src []byte, base int) (graph.Syntax, error) {
	var out graph.Syntax
	err := repomap.BorrowFacts(ctx, entry, src, repomap.DefinitionFacts, func(tree *ts.Tree, facts repomap.TreeFacts) error {
		return projectTree(ctx, &out, entry.Name, tree, facts, base)
	})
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
	out.Malformed = root.HasErrorOrMissing()
	if name == "cairo" && out.Malformed && publicModifier(root, src, lang) {
		out.Malformed = false
		out.RecoveredPublic = true
	}
	base += len(facts.Definitions)
	if err := graph.AdmitSyntax(ctx, base+1); err != nil {
		return err
	}
	if err := walk(ctx, out, root, lang, name == "go" || name == "python", base); err != nil {
		return err
	}
	if name == "yaml" && yamlLostScalar(out.Nodes, src) {
		out.Malformed = true
	}
	out.Declarations = make([]graph.Declaration, 0, len(facts.Definitions))
	for _, d := range facts.Definitions {
		out.Declarations = append(out.Declarations, graph.Declaration{Name: d.Name, Kind: d.Kind, Start: d.StartByte, End: d.EndByte})
	}
	return ctx.Err()
}

// Keep stack growth proportional to depth, even for very wide lists.
func walk(ctx context.Context, out *graph.Syntax, root *ts.Node, lang *ts.Language, comments bool, base int) error {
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
		if child.IsExtra() {
			continue
		}
		if len(out.Nodes) >= graph.MaxNodes || len(stack) >= 1024 {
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
