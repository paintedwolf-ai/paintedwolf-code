package repomap

import (
	"context"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// SourceTags lets external tests tag source the way the file outline does.
var SourceTags = sourceTags

// NodeVisits counts the nodes that are looked at to read the definitions of a
// tree, and to judge each of its nodes as one.
func NodeVisits(ctx context.Context, entry grammars.LangEntry, tree *gotreesitter.Tree) int {
	w := newTreeWalk(ctx, entry.Name, tree)
	tagTreeWithQuery(w, defaultTaggerCache.slot(entry).query, tree)
	gotreesitter.Walk(tree.RootNode(), func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		signatureBroken(node, node, w)
		return gotreesitter.WalkContinue
	})
	return w.visits
}
