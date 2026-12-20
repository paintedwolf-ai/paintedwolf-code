package repomap

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

var (
	ErrDefinitionIncomplete  = errors.New("definition analysis stopped before parsing completed")
	ErrDefinitionUnavailable = errors.New("definition analysis is unavailable")
)

// DefinitionSpan is a tagged definition with its full CST source span.
type DefinitionSpan struct {
	Kind      string
	Name      string
	StartByte int
	EndByte   int
	StartRow  int // 0-based
	StartCol  int
	EndRow    int
	EndCol    int
	NameLine  int // 1-based start line of @name
	FirstLine int // 1-based inclusive start line
	LastLine  int // 1-based inclusive end line
}

// DefinitionSpans returns parser definition spans.
func DefinitionSpans(ctx context.Context, langName, filename string, src []byte) (spans []DefinitionSpan, language string, supported bool, err error) {
	entry := detectLangEntry(langName, filename)
	if entry == nil {
		return nil, "", false, nil
	}
	language = entry.Name
	parsed := defaultTaggerCache.tag(ctx, *entry, src)
	spans, err = parsed.definitions()
	return spans, language, true, err
}

// DefinitionSpansWithTree returns parser definition spans and the parsed tree
// when available. Callers own any non-nil returned tree and must call Release.
func DefinitionSpansWithTree(ctx context.Context, langName, filename string, src []byte) (spans []DefinitionSpan, language string, supported bool, tree *gotreesitter.Tree, err error) {
	entry := detectLangEntry(langName, filename)
	if entry == nil {
		return nil, "", false, nil, nil
	}
	language = entry.Name
	parsed := defaultTaggerCache.tagWithOptions(ctx, *entry, src, DefinitionFacts, true)
	spans, err = parsed.definitions()
	if err != nil {
		if parsed.tree != nil {
			parsed.tree.Release()
		}
		return nil, language, true, nil, err
	}
	return spans, language, true, parsed.tree, nil
}

func (parsed tagParseResult) definitions() ([]DefinitionSpan, error) {
	if parsed.failure != nil {
		if parsed.failure.Incomplete() {
			return nil, errors.Join(ErrDefinitionIncomplete, parsed.failure)
		}
		return nil, errors.Join(ErrDefinitionUnavailable, parsed.failure)
	}
	if parsed.noTagger {
		return nil, ErrDefinitionUnavailable
	}
	return parsed.facts.Definitions, nil
}

func detectLangEntry(langName, filename string) *grammars.LangEntry {
	if n := strings.TrimSpace(langName); n != "" {
		return grammars.DetectLanguageByName(n)
	}
	if filename != "" {
		return filekind.GrammarForPath(filename)
	}
	return nil
}
