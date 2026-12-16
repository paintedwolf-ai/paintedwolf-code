package sourcenav

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	ts "github.com/odvcencio/gotreesitter"
)

// AnalyzeSource projects one authorized revision through the shared navigation
// query. A caller may supply an analysis scope for concurrent readers. Only
// detached facts leave the callback, never a tree or borrowed node.
func AnalyzeSource(ctx context.Context, path string, src []byte) (repomap.FileTagOutcome, error) {
	return analyzeRevision(ctx, path, src, MaxRevisionBytes)
}

func analyzeRevision(ctx context.Context, path string, src []byte, limit int) (repomap.FileTagOutcome, error) {
	if err := ctx.Err(); err != nil {
		return repomap.FileTagOutcome{}, err
	}
	if len(src) > limit {
		return repomap.FileTagOutcome{}, errors.New("navigation revision exceeds capture limit")
	}
	entry := filekind.Detect(ctx, filekind.DetectReq{Filename: filepath.Base(path), HeadSample: src, Mode: filekind.DepthDeep}).Grammar
	if entry == nil {
		return repomap.FileTagOutcome{}, errors.New("unknown navigation grammar")
	}
	// The owner derives Markdown section boundaries from its Markdown parser.
	if entry.Name == "markdown" {
		out, tree := repomap.TagsFromBytesWithGrammar(ctx, path, src, entry, repomap.NavigationFacts)
		if tree != nil {
			tree.Release()
		}
		if out.Failure != nil {
			return repomap.FileTagOutcome{}, out.Failure
		}
		return out, ctx.Err()
	}
	if limit > MaxRevisionBytes {
		if out, used, err := navcapture.CaptureNavigation(ctx, path, entry.Name, src); used {
			return out, err
		}
	}
	var out repomap.FileTagOutcome
	err := repomap.BorrowFacts(ctx, *entry, src, repomap.NavigationFacts, func(tree *ts.Tree, facts repomap.TreeFacts) error {
		if !facts.HasTagger || tree.RootNode() == nil || tree.RootNode().HasErrorOrMissing() {
			return errors.New("unavailable navigation captures")
		}
		out = facts.FileTags(path, entry.Name)
		return ctx.Err()
	})
	if err != nil {
		return repomap.FileTagOutcome{}, err
	}
	return out, nil
}
