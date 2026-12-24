package repomap

import (
	"context"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// NavigationTags lets external tests tag source the way the file outline does.
var NavigationTags = navigationTags

// NodeVisits counts the nodes that each walk over a tree looks at.
func NodeVisits(ctx context.Context, entry grammars.LangEntry, tree *gotreesitter.Tree) map[string]int {
	visits := map[string]int{}
	root, slot := tree.RootNode(), defaultTaggerCache.slot(entry)
	facts, _ := slot.extract(context.WithoutCancel(ctx), entry.Name, tree, DefinitionFacts)
	for walk, read := range map[string]func(*treeWalk){
		"definitions": func(w *treeWalk) { tagTreeWithQuery(w, slot.query, tree) },
		"units":       func(w *treeWalk) { extractStructuralUnits(w, root, facts.Definitions, nil) },
		"calls":       func(w *treeWalk) { callReferences(w, root, facts.Tags, facts.Definitions) },
		"callables":   func(w *treeWalk) { extractCallableFacts(w, root, facts.Definitions) },
		"embedded":    func(w *treeWalk) { embeddedRegions(w, tree) },
	} {
		w := newTreeWalk(ctx, entry.Name, tree)
		read(w)
		visits[walk] = w.visits
	}
	return visits
}
