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

// PlanPull decides how the fetched commit joins the branch. commands are the
// caller's own command with each way to join named.
func (m GitMutations) PlanPull(ctx context.Context, dir string, source git.PullSource, operands []string, asked git.PullOptions, commands map[git.PullJoin]string) (git.OperationRequest, error) {
	request, err := m.Git.PlanPull(ctx, dir, source, operands, asked)
	var diverged *git.PullDiverged
	if errors.As(err, &diverged) {
		data := diverged.Data()
		data["git_pull_merge_command"] = commands[git.PullByMerge]
		data["git_pull_rebase_command"] = commands[git.PullByRebase]
		return request, &toolrejection.ToolReject{Code: diverged.Code(), Data: data}
	}
	return request, err
}
