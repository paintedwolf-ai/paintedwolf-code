package native

import (
	"context"
	"errors"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Restore restores active-root paths, folders included, in the index, the work
// tree or both after host review. It returns the paths it changed.
func (m GitMutations) Restore(ctx context.Context, tctx tools.ToolContext, opts git.GitRestoreOpts) ([]string, error) {
	restored, _, err := m.restore(ctx, tctx, "git_restore", opts)
	return restored, err
}

// CheckoutPaths restores paths as git checkout [REF] -- PATH does. It also
// returns how many files it wrote.
func (m GitMutations) CheckoutPaths(ctx context.Context, tctx tools.ToolContext, ref string, paths []string) ([]string, int, error) {
	_, managed, err := privategit.WorkerViewFolder(m.PrivateGit, tools.HostWriteRoot(tctx), tools.WorkerFolderName(tctx))
	if err != nil {
		return nil, 0, err
	}
	if err := workerGitPrecondition(tctx, managed); err != nil {
		return nil, 0, err
	}
	return m.restore(ctx, tctx, "git_checkout", git.GitRestoreOpts{Paths: paths, Source: ref, Staged: ref != "", Worktree: true, Checkout: true})
}

func (m GitMutations) restore(ctx context.Context, tctx tools.ToolContext, tool string, opts git.GitRestoreOpts) (restored []string, written int, err error) {
	hostRoot := tools.HostWriteRoot(tctx)
	gitRoot, _, err := privategit.WorkerViewFolder(m.PrivateGit, hostRoot, tools.WorkerFolderName(tctx))
	if err != nil {
		return nil, 0, err
	}
	gitPaths := make([]string, 0, len(opts.Paths))
	for _, relPath := range opts.Paths {
		gitPath, err := m.restoreOperand(ctx, tctx, tool, hostRoot, relPath)
		if err != nil {
			return nil, 0, err
		}
		gitPaths = append(gitPaths, gitPath)
	}
	opts.Paths = gitPaths
	var saved []string
	opts.Review = func(ctx context.Context, files []git.RestoreFile) error {
		for _, file := range files {
			restored = append(restored, file.Path)
			if !file.IndexOnly {
				saved = append(saved, file.Path)
				if file.After.Exists {
					written++
				}
			}
		}
		restored = slices.Compact(restored)
		return reviewGitFiles(ctx, tctx, m.Boundary, tool, files)
	}
	if m.BeforeWorktree != nil {
		if err := m.BeforeWorktree(ctx); err != nil {
			return nil, 0, err
		}
	}
	ctx, err = tools.GitHistoryContext(ctx, tctx)
	if err != nil {
		return nil, 0, err
	}
	if err := m.Git.Restore(ctx, gitRoot, opts); err != nil {
		var limitErr *git.RestorePathLimitError
		if errors.As(err, &limitErr) {
			return nil, 0, &toolrejection.ToolReject{
				Code: policycode.GitRestoreBulkDenied,
				Data: map[string]any{"max_paths": limitErr.Max, "requested": limitErr.Count},
			}
		}
		return nil, 0, err
	}
	for _, path := range saved {
		tctx.RecordSourcePath(path, api.NavigationEntryKindFile)
	}
	return restored, written, nil
}

// restoreOperand resolves a named file or folder without following its last
// part. The write scope applies to each file below it, in the review.
func (m GitMutations) restoreOperand(ctx context.Context, tctx tools.ToolContext, tool, hostRoot, relPath string) (string, error) {
	if filepath.Clean(relPath) == "." {
		return ".", nil
	}
	deny := func(path string) error {
		code := policycode.GitRestorePathDenied
		if tool != "git_restore" {
			code = policycode.GitPathDenied
		}
		return &toolrejection.ToolReject{Code: code, Data: map[string]any{"path": filepath.ToSlash(path), "tool": tool}}
	}
	// Only the files that change are recorded.
	unrecorded := tctx
	unrecorded.Source.MutationRecorder = nil
	blocker, err := fspath.FolderBlocker(hostRoot, relPath)
	if err != nil {
		return "", err
	}
	resolved, err := projectpaths.ResolveWriteRootRelative(ctx, m.Boundary, unrecorded, relPath, projectpaths.BlockedParent{Replaced: blocker}, nil)
	if err != nil {
		return "", writePathReject(ctx, m.Boundary, tctx, filepath.ToSlash(relPath), tctx.ProfileID(), tool, err, deny)
	}
	gitPath, ok := gitRelativeWritePath(hostRoot, resolved.Abs)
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
