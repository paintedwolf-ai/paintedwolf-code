package repomap

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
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
}

// DefinitionSpans returns the definitions of a file and of the scripts in it.
func DefinitionSpans(ctx context.Context, langName, filename string, src []byte) (spans []DefinitionSpan, language string, supported bool, err error) {
	entry := detectLangEntry(langName, filename)
	if entry == nil {
		return nil, "", false, nil
	}
	out := DocumentTags(ctx, filename, src, entry)
	switch {
	case out.Failure != nil && out.Failure.Incomplete():
		err = errors.Join(ErrDefinitionIncomplete, out.Failure)
	case out.Failure != nil:
		err = errors.Join(ErrDefinitionUnavailable, out.Failure)
	case out.Skip.NoTagger != 0 || out.Skip.Oversized != 0:
		err = ErrDefinitionUnavailable
	}
	return out.Definitions, entry.Name, true, err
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
