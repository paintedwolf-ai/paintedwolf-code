package coordinationrecords

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordrelations"
)

// readGitWorktree returns one row when the root is a linked Git worktree, or
// zero rows otherwise.
func (d Deps) readGitWorktree(ctx context.Context, _ recordrelations.Request) ([]recordrelations.GitWorktreeRow, []recordrelations.Incomplete, error) {
	wt, err := d.GitWorktree(ctx)
	if err != nil || wt == nil {
		return nil, nil, err
	}
	return []recordrelations.GitWorktreeRow{{
		Branch:      wt.Branch,
		BaseBranch:  wt.BaseBranch,
		AheadOfBase: int64(wt.AheadOfBase),
		BehindBase:  int64(wt.BehindBase),
	}}, nil, nil
}
