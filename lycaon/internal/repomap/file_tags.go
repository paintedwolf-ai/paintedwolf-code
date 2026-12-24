package repomap

import (
	"context"

	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// TagsFromBytesWithGrammar returns bounded definition tags for source bytes
// using a pre-detected grammar and the requested scope. Markdown uses
// Goldmark and never transfers a tree.
// Callers own any non-nil returned tree and must call Release on it.
func TagsFromBytesWithGrammar(ctx context.Context, relHint string, src []byte, entry *grammars.LangEntry, scope FactScope) (FileTagOutcome, *gotreesitter.Tree) {
	if len(src) > DefaultWalkMaxFileBytes {
		return FileTagOutcome{Skip: SkipStats{Oversized: 1}}, nil
	}
	if entry == nil {
		return FileTagOutcome{Skip: SkipStats{NoGrammar: 1}}, nil
	}
	return tagSourceWithGrammarTree(ctx, relHint, src, *entry, scope, true)
}

// DocumentTags returns the definitions of a document of any size, with those of
// its scripts. It derives no other navigation facts.
// Callers own any non-nil returned tree and must call Release on it.
func DocumentTags(ctx context.Context, relHint string, src []byte, entry grammars.LangEntry) (FileTagOutcome, *gotreesitter.Tree) {
	parsed := defaultTaggerCache.tagWithOptions(ctx, entry, src, DefinitionFacts, true)
	if parsed.failure != nil {
		return failedTags(entry.Name, parsed.failure), nil
	}
	embedded := analyzeEmbedded(ctx, entry.Name, parsed.tree, src, DefinitionFacts, nil)
	if embedded.failure != nil {
		parsed.tree.Release()
		return failedTags(entry.Name, embedded.failure), nil
	}
	parsed.facts.Embedded, parsed.facts.Gaps = embedded.declarations, embedded.gaps
	return parsed.facts.FileTags(relHint, entry.Name, src), parsed.tree
}
