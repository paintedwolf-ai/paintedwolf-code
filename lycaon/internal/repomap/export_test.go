package repomap

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
)

// NavigationTags lets external tests tag source the way the file outline does.
var NavigationTags = navigationTags

// navigationTags tags src through TagsFromBytesWithGrammar after the same
// grammar detection the file outline uses, releasing any retained tree.
func navigationTags(ctx context.Context, rel string, src []byte) FileTagOutcome {
	out, tree := TagsFromBytesWithGrammar(ctx, rel, src, detectGrammar(ctx, filepath.Base(strings.TrimSpace(rel)), src, filekind.DepthDeep), NavigationFacts)
	if tree != nil {
		tree.Release()
	}
	return out
}
