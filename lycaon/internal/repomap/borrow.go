package repomap

import (
	"context"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// RegionVisitor borrows a child tree and detached local facts. Start and
// end are the half-open host byte range. Release belongs to the host.
type RegionVisitor func(start, end int, language string, tree *gotreesitter.Tree, facts TreeFacts) error

// BorrowFacts supplies a read-only, exclusively borrowed tree during visit.
// Never edit, release or keep tree, its source or any node. Facts are detached.
// Each call owns a single parse. Missing tag support still permits a syntax
// visitor. The ...WithTree ownership-transfer APIs remain exclusive.
func BorrowFacts(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, visit func(*gotreesitter.Tree, TreeFacts) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = analysisPanic(entry.Name, len(src), r)
		}
	}()
	if visit == nil || entry.Language == nil || scope > NavigationFacts {
		return errors.New("repomap: invalid tree borrow")
	}
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		return failure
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

func (f TreeFacts) clone() TreeFacts {
	f.Tags = slices.Clone(f.Tags)
	f.Definitions = slices.Clone(f.Definitions)
	f.Calls = slices.Clone(f.Calls)
	f.Units = slices.Clone(f.Units)
	f.Callables = slices.Clone(f.Callables)
	return f
}
