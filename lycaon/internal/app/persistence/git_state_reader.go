package persistence

import (
	"context"
	"errors"
	"log/slog"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/sourceledger"
)

// gitStateReader observes live repository positions for the source ledger's
// transition minting: .git reads for position where they can tell, the git engine
// otherwise and for the reflog.
type gitStateReader struct {
	mgr *git.Manager
}

var _ sourceledger.GitStateReader = gitStateReader{}

func (r gitStateReader) HeadState(ctx context.Context, rootAbs string) gitstate.State {
	if _, err := gitrepo.Discover(rootAbs); errors.Is(err, gitrepo.ErrNotRepository) {
		return gitstate.State{Repo: gitstate.RepoAbsent}
	} else if err != nil {
		return gitstate.State{Repo: gitstate.RepoUnreadable}
	}
	head, _, err := git.ResolveFullRef(ctx, rootAbs, "HEAD")
	if err != nil {
		return gitstate.State{Repo: gitstate.RepoUnreadable, Reason: err.Error()}
	}
	// A branch without commits still names itself: a repository with an empty
	// position, not an unreadable one.
	branch, branchErr := git.ReadBranch(rootAbs)
	if branchErr != nil && !errors.Is(branchErr, git.ErrRefNotFound) {
		slog.WarnContext(ctx, "read git branch failed", "root", rootAbs, "error", branchErr)
	}
	return gitstate.State{Repo: gitstate.RepoPresent, HeadCommit: head, HeadRef: branch}
}

func (r gitStateReader) RefLogHead(ctx context.Context, rootAbs string, limit int) ([]gitstate.RefLogEntry, error) {
	rows, err := r.mgr.RefLogHead(ctx, rootAbs, limit)
	if err != nil {
		return nil, err
	}
	out := make([]gitstate.RefLogEntry, 0, len(rows))
	for _, row := range rows {
		out = append(out, gitstate.RefLogEntry{Commit: row.Commit, When: row.When, Subject: row.Subject})
	}
	return out, nil
}
