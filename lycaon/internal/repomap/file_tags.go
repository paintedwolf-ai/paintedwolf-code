package repomap

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// TagsFromBytes returns the navigation facts of source bytes. It joins the
// parse of the analysis scope that ctx carries.
func TagsFromBytes(ctx context.Context, relHint string, src []byte) FileTagOutcome {
	if len(src) > DefaultWalkMaxFileBytes {
		return FileTagOutcome{Skip: SkipStats{Oversized: 1}}
	}
	entry := detectGrammar(ctx, filepath.Base(strings.TrimSpace(relHint)), src, filekind.DepthDeep)
	if entry == nil {
		return FileTagOutcome{Skip: SkipStats{NoGrammar: 1}}
	}
	out, _ := tagSourceWithGrammarTree(ctx, relHint, src, *entry, NavigationFacts, false)
	return out
}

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
