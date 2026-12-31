package native

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Restore restores explicit active-root paths in the index, the work tree or
// both after host review. The result accompanies an error too.
func (m GitMutations) Restore(ctx context.Context, tctx tools.ToolContext, opts git.GitRestoreOpts) (git.OperationResult, error) {
	hostRoot := tools.HostWriteRoot(tctx)
	gitRoot, _, err := privategit.WorkerViewFolder(m.PrivateGit, hostRoot, tools.WorkerFolderName(tctx))
	if err != nil {
		return git.OperationResult{}, err
	}
	gitPaths := make([]string, 0, len(opts.Paths))
	restored := make([]string, 0, len(opts.Paths))
	for _, relPath := range opts.Paths {
		var resolved projectpaths.Resolved
		var err error
		if filepath.Clean(relPath) == "." {
			if err := assertGitRestorePath(ctx, m.Boundary, tctx, relPath, tctx.ProfileID()); err != nil {
				return git.OperationResult{}, err
			}
			resolved, err = projectpaths.ResolveWrite(ctx, m.Boundary, tctx, relPath)
		} else {
			resolved, err = resolveGitWriteTarget(ctx, tctx, m.Boundary, "git_restore", relPath, false, func(path string) error {
				return &toolrejection.ToolReject{Code: policycode.GitRestorePathDenied, Data: map[string]any{"path": filepath.ToSlash(path)}}
			})
		}
		if err != nil {
			return git.OperationResult{}, err
		}
		gitPath, ok := gitRelativeWritePath(hostRoot, resolved.Abs)
		if !ok {
			return git.OperationResult{}, &toolrejection.ToolReject{Code: policycode.GitRestorePathDenied, Data: map[string]any{"path": relPath}}
		}
		gitPaths = append(gitPaths, gitPath)
		restored = append(restored, gitPath)
	}
	opts.Paths = gitPaths
	reviewed := false
	opts.Review = func(ctx context.Context, files []git.RestoreFile) error {
		reviewed = true
		if err := reviewGitFiles(ctx, tctx, m.Boundary, "git_restore", files); err != nil {
			return err
		}
		if m.BeforeWorktree != nil {
			return m.BeforeWorktree(ctx)
		}
		return nil
	}
	result, err := m.Git.Restore(ctx, gitRoot, opts)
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
	if !reviewed && m.BeforeWorktree != nil {
		if err := m.BeforeWorktree(ctx); err != nil {
			return git.OperationResult{}, err
		}
	}
	for _, path := range restored {
		tctx.RecordSourcePath(path, api.NavigationEntryKindFile)
	}
	return result, nil
}

func assertGitRestorePath(
	ctx context.Context,
	boundary *sandbox.Boundary,
	tctx tools.ToolContext,
	relPath, profileID string,
) error {
	_, err := assertWritePath(ctx, boundary, tctx, relPath, profileID, "git_restore", func(path string) error {
		return &toolrejection.ToolReject{Code: policycode.GitRestorePathDenied, Data: map[string]any{"path": path}}
	})
	return err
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
func (m GitMutations) Commit(ctx context.Context, tc tools.ToolContext, request GitCommitRequest) (string, git.CommitStaging, error) {
	cwd, _, err := privategit.WorkerViewFolder(m.PrivateGit, tools.HostWriteRoot(tc), tools.WorkerFolderName(tc))
	if err != nil {
		return "", git.CommitStaging{}, err
	}
	var staging git.CommitStaging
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
	ctx, historyErr := tools.GitHistoryContext(ctx, tc)
	if historyErr != nil {
		return "", git.CommitStaging{}, historyErr
	}
	if m.BeforeWorktree != nil && len(staged) > 0 {
		if err := m.BeforeWorktree(ctx); err != nil {
			return "", git.CommitStaging{}, err
		}
	}
	hash, err := m.Git.Commit(ctx, cwd, git.GitCommitOpts{Message: request.Message, Paths: staged, Amend: request.Amend,
		IdentityName: request.IdentityName, IdentityEmail: request.IdentityEmail})
	if err != nil {
		return hash, staging, err
	}
	return hash, staging, nil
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
