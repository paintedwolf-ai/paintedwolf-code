package repomap

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// BorrowFacts supplies a read-only tree during visit. Never edit, release or
// keep the tree or any node. Facts are detached. Missing tag support still
// permits a syntax visitor.
func BorrowFacts(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, visit func(*gotreesitter.Tree, TreeFacts) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = analysisPanic(entry.Name, len(src), r)
		}
	}()
	if visit == nil || entry.Language == nil || scope > NavigationFacts {
		return errors.New("repomap: invalid tree borrow")
	}
	tree, err := tsparse.Parse(ctx, entry.Language(), src, tsparse.Analysis)
	if err != nil {
		return err
	}
	defer tree.Release()
	facts, err := AnalyzeTree(ctx, entry, tree, scope)
	if err != nil {
		return err
	}
	if err := visit(tree, facts); err != nil {
		return err
	}
	return ctx.Err()
}
