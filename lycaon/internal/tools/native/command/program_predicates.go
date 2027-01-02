package command

import (
	"context"
	"errors"
	"io/fs"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// framePredicates answers test, [ and [[ file predicates from the statement's
// directory frame through the program's own path binding: scope and
// confinement refusals stay typed, a missing entry is false.
type framePredicates struct {
	paths  *projectpaths.ProgramPaths
	run    *programRun
	review projectpaths.ReadReview
}

var _ commandprogram.PredicateFiles = framePredicates{}

func (p framePredicates) TestPath(ctx context.Context, _ toolcontract.OperationInvocation, operator, path string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if path == "" {
		return false, nil
	}
	if err := p.run.checkFile(ctx, p.paths, operator, path, false); err != nil {
		return false, err
	}
	bound, err := p.paths.Bind(ctx, path, false)
	if err != nil {
		paths, reviewErr := p.paths.Reviewed(ctx, path, err, p.review)
		if reviewErr == nil {
			bound, err = paths.Bind(ctx, path, false)
		} else {
			err = reviewErr
		}
	}
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return bound.TestPath(operator)
}
