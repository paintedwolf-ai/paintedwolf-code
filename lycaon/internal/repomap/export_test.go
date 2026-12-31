package repomap

import (
	"context"

	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// SourceTags lets external tests tag source the way the file outline does.
var SourceTags = sourceTags

// AnalyzeTree reads the facts of a tree that its caller parsed.
func AnalyzeTree(ctx context.Context, entry grammars.LangEntry, tree *gotreesitter.Tree) (TreeFacts, error) {
	read := syntaxhealth.Reading{Tree: tree}
	if tree != nil {
		read.Source = tree.Source()
	}
	return factsOf(ctx, entry, read)
}

// LineReads counts the bytes that are read to describe the definitions of src.
func LineReads(facts TreeFacts, src []byte) int {
	text := newLineTexts(src)
	facts.fileTags("", "", text)
	return text.read
}

// NodeVisits counts the nodes that are looked at to read the definitions of a
// tree, and to judge each of its nodes as one.
func NodeVisits(ctx context.Context, entry grammars.LangEntry, tree *gotreesitter.Tree) int {
	w := newTreeWalk(ctx, entry.Name, tree, tree.Source())
	_, _ = tagTreeWithQuery(w, defaultTaggerCache.slot(entry).query, tree)
	gotreesitter.Walk(tree.RootNode(), func(node *gotreesitter.Node, _ int) gotreesitter.WalkAction {
		signatureBroken(node, node, w)
		return gotreesitter.WalkContinue
	})
	return w.visits
}
