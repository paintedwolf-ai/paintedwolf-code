package sourceparse

import (
	"bytes"
	"context"

	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	ts "github.com/odvcencio/gotreesitter"
)

type childRange struct {
	start, end int
	language   string
}

type childSyntax struct {
	entries map[childRange]graph.Syntax
	cost    int
}

func (c *childSyntax) take(start, end int, language string) (graph.Syntax, bool) {
	if c == nil {
		return graph.Syntax{}, false
	}
	key := childRange{start, end, language}
	syn, ok := c.entries[key]
	delete(c.entries, key)
	return syn, ok
}

// ParseNavigation uses the single-file lease from graph.Cache.BeginProjection.
// The owning capture separately accounts for source bytes, returned facts
// and Syntax.RetainedBytes before releasing the lease. No tree escapes.
func (p *Parser) ParseNavigation(ctx context.Context, file graph.File, src []byte) (graph.Syntax, repomap.TreeFacts, error) {
	var syn graph.Syntax
	var result repomap.TreeFacts
	err := graph.ProjectCapture(ctx, file, src, func(ctx context.Context) error {
		entry, err := grammarFor(file, src)
		if err != nil {
			return err
		}
		ctx = p.Scope(ctx)
		children := childSyntax{entries: map[childRange]graph.Syntax{}}
		region := func(start, end int, language string, tree *ts.Tree, facts repomap.TreeFacts) error {
			if start < 0 || start >= end || end > len(src) || !bytes.Equal(tree.Source(), src[start:end]) {
				return graph.ErrSyntax
			}
			if file.Lang != "vue" || language == "css" {
				return nil
			}
			var child graph.Syntax
			if err := projectTree(ctx, &child, language, tree, facts, children.cost); err != nil {
				return err
			}
			children.cost += cap(child.Nodes) + cap(child.Comments) + cap(child.Declarations)
			children.entries[childRange{start, end, language}] = child
			return nil
		}
		var listed []repomap.EmbeddedRegion
		visit := func(tree *ts.Tree, facts repomap.TreeFacts) error {
			if !facts.HasTagger || tree.RootNode() == nil || tree.RootNode().HasErrorOrMissing() {
				return graph.ErrSyntax
			}
			result = facts
			listed = repomap.EmbeddedRegions(file.Lang, tree)
			return projectTree(ctx, &syn, file.Lang, tree, facts, children.cost)
		}
		if err := repomap.BorrowNavigation(ctx, *entry, src, region, visit); err != nil {
			return err
		}
		if file.Lang == "vue" {
			syn, err = p.regions(ctx, src, syn, listed, &children)
			if err != nil {
				return err
			}
		}
		if syn.Malformed {
			return graph.ErrSyntax
		}
		return ctx.Err()
	})
	if err != nil {
		return graph.Syntax{}, repomap.TreeFacts{}, err
	}
	return syn, result, nil
}
