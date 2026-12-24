package native

import (
	"context"
	"io"

	"github.com/lycaon/lycaon/internal/git"
)

// FetchPull fetches for a pull and names the one commit to take; Operate then
// joins it to the branch. A fetch that marks no such commit is refused.
func (m GitMutations) FetchPull(ctx context.Context, dir string, operands []string, quiet bool, stdout io.Writer) (git.PullSource, []byte, int, error) {
	source, diagnostics, code, err := m.Git.FetchPull(ctx, dir, operands, quiet, stdout)
	return source, diagnostics, code, preconditionReject(err, "git_pull")
}
