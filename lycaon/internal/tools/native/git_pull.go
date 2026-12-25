package native

import (
	"context"
	"errors"
	"io"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// FetchPull fetches for a pull and names the one commit to take; Operate then
// joins it to the branch as mode says. A fetch that marks no such commit is refused.
func (m GitMutations) FetchPull(ctx context.Context, dir string, operands []string, mode git.PullMode, quiet bool, stdout io.Writer) (git.PullSource, []byte, int, error) {
	source, diagnostics, code, err := m.Git.FetchPull(ctx, dir, operands, quiet, stdout)
	var refusal *git.PullRefusal
	if errors.As(err, &refusal) {
		refusal.Mode = mode
		err = &toolrejection.ToolReject{Code: refusal.Code(), Data: refusal.Data()}
	}
	return source, diagnostics, code, preconditionReject(err, "git_pull")
}
