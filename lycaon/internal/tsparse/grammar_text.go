package tsparse

import (
	"slices"

	"github.com/odvcencio/gotreesitter"
)

// GrammarText returns src as its grammar can read it. Positions in the tree
// are positions in src. Every reader that reports on a file parses this text,
// or health and definitions disagree about it.
func GrammarText(lang *gotreesitter.Language, src []byte) []byte {
	if lang == nil || len(src) == 0 {
		return src
	}
	switch lang.Name {
	case "css":
		return normalizeModernCSS(src)
	case "dockerfile":
		// The grammar ends every instruction with a line break.
		if src[len(src)-1] != '\n' {
			return append(slices.Clip(src), '\n')
		}
	}
	return src
}
