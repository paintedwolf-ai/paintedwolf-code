package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// Restore restores active-root paths, folders included, in the index, the work
// tree or both after host review. The result accompanies an error too.
func (m GitMutations) Restore(ctx context.Context, tctx tools.ToolContext, opts git.GitRestoreOpts) (git.OperationResult, error) {
	result, _, err := m.restore(ctx, tctx, "git_restore", opts)
	return result, err
}

// CheckoutPaths restores paths as git checkout [REF] -- PATH does. It also
// returns how many files it writes.
func (m GitMutations) CheckoutPaths(ctx context.Context, tctx tools.ToolContext, ref string, paths []string) (git.OperationResult, int, error) {
	return m.restore(ctx, tctx, "git_checkout", git.GitRestoreOpts{Paths: paths, Source: ref, Staged: ref != "", Worktree: true, Checkout: true})
}

func (m GitMutations) restore(ctx context.Context, tctx tools.ToolContext, tool string, opts git.GitRestoreOpts) (result git.OperationResult, written int, err error) {
	gitRoot, err := m.View.MutationRoot(tctx)
	if err != nil {
		return result, 0, err
	}
	gitPaths := make([]string, 0, len(opts.Paths))
	for _, relPath := range opts.Paths {
		gitPath, err := m.restoreOperand(ctx, tctx, tool, gitRoot, relPath)
		if err != nil {
			return result, 0, err
		}
		gitPaths = append(gitPaths, gitPath)
	}
	opts.Paths = gitPaths
	review := gitReview{tc: tctx, boundary: m.Boundary, tool: tool, root: gitRoot, stagedHere: m.stagedHere(tctx, gitRoot)}
	var saved []string
	recordFiles := func(files []git.RestoreFile) {
		saved = saved[:0]
		written = 0
		for _, file := range files {
			if !file.IndexOnly {
				saved = append(saved, file.Path)
				if file.After.Exists {
					written++
				}
			}
		}
	}
	opts.Approved = review.approved
	opts.BeforeWorktree = m.BeforeWorktree
	opts.Review = func(ctx context.Context, files []git.RestoreFile) error {
		recordFiles(files)
		return review.review(ctx, files)
	}
	opts.ReviewSaved = func(ctx context.Context, files []git.RestoreFile) error {
		recordFiles(files)
		return review.checkDiscarded(ctx, files)
	}
	ctx, err = tools.GitHistoryContext(ctx, tctx, gitRoot)
	if err != nil {
		return result, 0, err
	}
	result, err = m.Git.Restore(ctx, gitRoot, opts)
	review.settle(ctx, result)
	if err != nil {
		var limitErr *git.RestorePathLimitError
		if errors.As(err, &limitErr) {
			return result, 0, &toolrejection.ToolReject{
				Code: policycode.GitRestoreBulkDenied,
				Data: map[string]any{"max_paths": limitErr.Max, "requested": limitErr.Count},
			}
		}
		return result, 0, err
	}
	for _, path := range saved {
		tctx.RecordSourcePath(path, api.NavigationEntryKindFile)
	}
	return result, written, nil
}

// restoreOperand resolves a named file or folder without following its last
// part. The write scope applies to each file below it, in the review.
func (m GitMutations) restoreOperand(ctx context.Context, tctx tools.ToolContext, tool, gitRoot, relPath string) (string, error) {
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
	blocker, err := fspath.FolderBlocker(gitRoot, relPath)
	if err != nil {
		return "", err
	}
	resolved, err := resolveGitEntry(ctx, m.Boundary, unrecorded, relPath, projectpaths.BlockedParent{Replaced: blocker}, nil)
	if err != nil {
		return "", writePathReject(ctx, m.Boundary, tctx, filepath.ToSlash(relPath), tctx.ProfileID(), tool, err, deny)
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
	ctx, fromIndex, err := readForCommit(ctx, tc, cwd, staged)
	if err != nil {
		return "", git.CommitStaging{}, err
	}
	review := gitReview{tc: tc, boundary: m.Boundary, tool: "git_commit", root: cwd, restages: true, stagedHere: m.stagedHere(tc, cwd)}
	if err := review.check(ctx, nil, staged); err != nil {
		return "", git.CommitStaging{}, err
	}
	defer func() { review.settle(ctx, git.OperationResult{}) }()
	hash, err = m.Git.Commit(ctx, cwd, git.GitCommitOpts{Message: request.Message, Paths: staged, FromIndex: fromIndex, Amend: request.Amend,
		IdentityName: request.IdentityName, IdentityEmail: request.IdentityEmail})
	return hash, staging, err
}

// GitEntryAbs is where a path of Git's index lies, in the repository at root.
func GitEntryAbs(root, rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }

// readForCommit asks about the files under a rule whose content the commit takes
// from disk, and returns the context in which Git may read them. Where the index
// holds the same content already, the commit takes that and nobody is asked. Git
// records only the target of a link.
func readForCommit(ctx context.Context, tc tools.ToolContext, root string, paths []string) (reading context.Context, fromIndex []string, err error) {
	closed := pathrule.Close(tc.Files.PathRules)
	if tc.Files.FileReadReview == nil || closed == nil {
		return ctx, nil, nil
	}
	ruled := slices.DeleteFunc(slices.Clone(paths), func(rel string) bool {
		place := GitEntryAbs(root, rel)
		info, err := os.Lstat(place)
		_, held := closed.At(place, pathrule.Read)
		return err != nil || !info.Mode().IsRegular() || !held
	})
	if fromIndex, err = git.StagedAsOnDisk(ctx, root, ruled); err != nil {
		return ctx, nil, err
	}
	var reads []string
	for _, rel := range ruled {
		if !slices.Contains(fromIndex, rel) {
			reads = append(reads, GitEntryAbs(root, rel))
		}
	}
	if err := tc.ReviewFileReads(ctx, reads...); err != nil {
		return ctx, nil, err
	}
	reading, err = gitexec.Approved(ctx, reads, nil)
	return reading, fromIndex, err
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
	resolved, err := projectpaths.ResolveReviewEntry(ctx, boundary, tctx, relPath)
	if err == nil {
		// The folder of a link was resolved; following the link itself would
		// judge the place it leads to, which Git does not record. An entry
		// whose folder has become a file is in the index alone.
		assert := assertResolvedProfileWriteScope
		info, statErr := os.Lstat(resolved.Abs)
		if statErr == nil && info.Mode()&os.ModeSymlink != 0 || errors.Is(statErr, syscall.ENOTDIR) {
			assert = assertResolvedProfileWriteGlobs
		}
		err = assert(ctx, boundary, tctx, resolved, relPath, "git_commit")
	}
	if err != nil {
		return writePathReject(ctx, boundary, tctx, filepath.ToSlash(relPath), profileID, "git_commit", err, deny)
	}
	return err
}
