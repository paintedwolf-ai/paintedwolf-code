package repomap

import (
	"context"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// SourceTags lets external tests tag source the way the file outline does.
var SourceTags = sourceTags

// NodeVisits counts the nodes that reading the definitions of a tree looks at.
func NodeVisits(ctx context.Context, entry grammars.LangEntry, tree *gotreesitter.Tree) int {
	w := newTreeWalk(ctx, entry.Name, tree)
	tagTreeWithQuery(w, defaultTaggerCache.slot(entry).query, tree)
	return w.visits
}
