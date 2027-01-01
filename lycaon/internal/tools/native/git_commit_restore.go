package native

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Restore restores active-root paths, folders included, in the index, the work
// tree or both after host review. The result accompanies an error too.
func (m GitMutations) Restore(ctx context.Context, tctx tools.ToolContext, opts git.GitRestoreOpts) (git.OperationResult, error) {
	gitRoot, err := m.View.MutationRoot(tctx)
	if err != nil {
		return git.OperationResult{}, err
	}
	gitPaths := make([]string, 0, len(opts.Paths))
	for _, relPath := range opts.Paths {
		gitPath, err := m.restoreOperand(ctx, tctx, gitRoot, relPath)
		if err != nil {
			return git.OperationResult{}, err
		}
		gitPaths = append(gitPaths, gitPath)
	}
	opts.Paths = gitPaths
	review := gitReview{tc: tctx, boundary: m.Boundary, tool: "git_restore"}
	var saved []string
	opts.Review = func(ctx context.Context, files []git.RestoreFile) error {
		for _, file := range files {
			if !file.IndexOnly {
				saved = append(saved, file.Path)
			}
		}
		return review.review(ctx, files)
	}
	if m.BeforeWorktree != nil {
		if err := m.BeforeWorktree(ctx); err != nil {
			return git.OperationResult{}, err
		}
	}
	result, err := m.Git.Restore(ctx, gitRoot, opts)
	review.keepReservations(result)
	if err != nil {
		var limitErr *git.RestorePathLimitError
		if errors.As(err, &limitErr) {
			return result, &toolrejection.ToolReject{
				Code: policycode.GitRestoreBulkDenied,
				Data: map[string]any{"max_paths": limitErr.Max, "requested": limitErr.Count},
			}
		}
		return result, err
	}
	for _, path := range saved {
		tctx.RecordSourcePath(path, api.NavigationEntryKindFile)
	}
	return result, nil
}

// restoreOperand resolves a named file or folder without following its last
// part. The write scope applies to each file below it, in the review.
func (m GitMutations) restoreOperand(ctx context.Context, tctx tools.ToolContext, gitRoot, relPath string) (string, error) {
	if filepath.Clean(relPath) == "." {
		return ".", nil
	}
	deny := func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.GitRestorePathDenied, Data: map[string]any{"path": filepath.ToSlash(path)}}
	}
	// Only the files that change are recorded.
	unrecorded := tctx
	unrecorded.Source.MutationRecorder = nil
	resolved, err := projectpaths.ResolveWriteRootRelative(ctx, m.Boundary, unrecorded, relPath, false, nil)
	if err != nil {
		return "", writePathReject(ctx, m.Boundary, tctx, filepath.ToSlash(relPath), tctx.ProfileID(), "git_restore", err, deny)
	}
	gitPath, ok := gitRelativeWritePath(gitRoot, resolved.Abs)
	if !ok {
		return "", deny(relPath)
	}
	return gitPath, nil
}

func gitRelativeWritePath(hostRoot, resolvedAbs string) (string, bool) {
	if rel, err := filepath.Rel(hostRoot, resolvedAbs); err == nil && !sandbox.HasParentTraversal(rel) {
		return filepath.ToSlash(rel), true
	}
	if canonRoot, err := filepath.EvalSymlinks(hostRoot); err == nil {
		if rel, err := filepath.Rel(canonRoot, resolvedAbs); err == nil && !sandbox.HasParentTraversal(rel) {
			return filepath.ToSlash(rel), true
		}
	}
	return "", false
}

// GitCommitRequest is one commit: explicit paths stay explicit; without
// them the session's authored paths, plus any it staged itself, are
// committed and unrelated staged work is left as it is.
type GitCommitRequest struct {
	Message string
	Paths   []string
	// Staged are paths this session staged through git add.
	Staged []string
	Amend  bool
	// IdentityName and IdentityEmail override the recorded author and
	// committer for this commit, as git -c user.name/user.email does.
	IdentityName, IdentityEmail string
}

// Commit admits, records and creates or amends one commit.
func (m GitMutations) Commit(ctx context.Context, tc tools.ToolContext, request GitCommitRequest) (hash string, staging git.CommitStaging, err error) {
	cwd, err := m.View.MutationRoot(tc)
	if err != nil {
		return "", git.CommitStaging{}, err
	}
	switch {
	case len(request.Paths) > 0:
		staging = git.CommitStaging{Paths: request.Paths}
	case request.Amend && len(request.Staged) == 0:
		// A message-only amend commits no paths.
	default:
		if m.BeforeWorktree != nil {
			if err := m.BeforeWorktree(ctx); err != nil {
				return "", git.CommitStaging{}, err
			}
		}
		var err error
		staging, err = sessionCommitStaging(ctx, m.Git, tc, cwd, request.Staged)
		if err != nil {
			return "", git.CommitStaging{}, err
		}
	}
	staged := make([]string, 0, len(staging.Paths))
	for _, relPath := range staging.Paths {
		if err := assertGitCommitPath(ctx, m.Boundary, tc, relPath, tc.ProfileID()); err != nil {
			return "", git.CommitStaging{}, err
		}
		staged = append(staged, filepath.ToSlash(relPath))
	}
	staging.Paths = staged
	ctx, historyErr := tools.GitHistoryContext(ctx, tc, cwd)
	if historyErr != nil {
		return "", git.CommitStaging{}, historyErr
	}
	if m.BeforeWorktree != nil && len(staged) > 0 {
		if err := m.BeforeWorktree(ctx); err != nil {
			return "", git.CommitStaging{}, err
		}
	}
	hash, err = m.Git.Commit(ctx, cwd, git.GitCommitOpts{Message: request.Message, Paths: staged, Amend: request.Amend,
		IdentityName: request.IdentityName, IdentityEmail: request.IdentityEmail})
	return hash, staging, err
}

func assertGitCommitPath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) error {
	deny := func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.GitCommitPathDenied, Data: map[string]any{"path": path}}
	}
	if sandbox.HasParentTraversal(relPath) {
		return deny(filepath.ToSlash(relPath))
	}
	resolved, err := projectpaths.ResolveReview(ctx, boundary, tctx, relPath)
	if err == nil {
		err = assertResolvedProfileWriteScope(ctx, boundary, tctx, resolved, relPath, "git_commit")
	}
	if err != nil {
		return writePathReject(ctx, boundary, tctx, filepath.ToSlash(relPath), profileID, "git_commit", err, deny)
	}
	return err
}
