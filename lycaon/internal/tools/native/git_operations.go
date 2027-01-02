package native

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/toolrejection"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// GitMutations is the mutation path of the git command forms: path admission,
// host review of every file effect, source history, and the Git owner's
// rehearsed, revalidated operation.
type GitMutations struct {
	Git      git.GitManager
	Boundary *sandbox.Boundary
	View     tools.GitView
	// BeforeWorktree publishes admitted inputs before Git inspects the tree.
	BeforeWorktree func(context.Context) error
	// SessionStaged names the paths that a session staged in the repository at root.
	SessionStaged func(sessionID, root string) []string
}

// stagedHere names the paths below root that the session of tc staged.
func (m GitMutations) stagedHere(tc tools.ToolContext, root string) []string {
	if m.SessionStaged == nil {
		return nil
	}
	return m.SessionStaged(tc.ChatSessionID(), root)
}

// CheckUnstaging stops a command that would take staged text out of the index
// which the session has not read and nothing else holds. The returned function
// reports, once the command has ended, what it took away.
func (m GitMutations) CheckUnstaging(ctx context.Context, tc tools.ToolContext, root string, paths []string) (settle func(), err error) {
	review := gitReview{tc: tc, boundary: m.Boundary, tool: "git_stage", root: root, stagedHere: m.stagedHere(tc, root)}
	err = review.check(ctx, nil, paths)
	return func() { review.settle(ctx, git.OperationResult{}) }, err
}

// WorktreeRemover removes the linked worktree at path.
type WorktreeRemover interface {
	RemoveWorktree(ctx context.Context, toplevel, path string) error
}

// RemoveWorktree removes a linked worktree of the repository at root. Git refuses
// one with work that is not committed, but not one with files that it ignores.
func (m GitMutations) RemoveWorktree(ctx context.Context, tc tools.ToolContext, worktrees WorktreeRemover, root string, place projectpaths.Resolved) error {
	folder := resolvedMutationTarget(place)
	var ignored []mutationTarget
	if _, err := os.Lstat(filepath.Join(place.Abs, ".git")); err == nil {
		entries, err := git.UntrackedEntries(ctx, place.Abs, true)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			rel := filepath.FromSlash(entry)
			ignored = append(ignored, mutationTarget{Abs: filepath.Join(folder.Abs, rel), Location: fseffect.Location{Root: folder.Location.Root, Rel: filepath.Join(folder.Location.Rel, rel)}})
		}
	}
	checked, err := checkTakenFrom(ctx, tc, nil, taking{removes: true, savesDrafts: true}, folder.Abs, ignored...)
	if err != nil {
		return err
	}
	err = worktrees.RemoveWorktree(ctx, root, place.Abs)
	if err == nil {
		checked.Report(ctx, tc)
	}
	return err
}

// Operate runs one reviewed repository operation in the active root. A
// precondition refusal returns before any effect; an attempted operation
// returns its observed result, with an error only when Git could not finish.
func (m GitMutations) Operate(ctx context.Context, tc tools.ToolContext, req git.OperationRequest) (result git.OperationResult, err error) {
	cwd, err := m.View.MutationRoot(tc)
	if err != nil {
		return git.OperationResult{}, err
	}
	root, err := projectpaths.ResolveReview(ctx, m.Boundary, tc, ".")
	if err != nil {
		return git.OperationResult{}, err
	}
	tool := "git_" + req.Kind
	for _, path := range req.Paths {
		if filepath.Clean(path) == "." {
			continue
		}
		if _, err := projectpaths.ResolveReviewEntry(ctx, m.Boundary, tc, path); err != nil {
			return git.OperationResult{}, err
		}
		if err := assertGitCommitPath(ctx, m.Boundary, tc, path, tc.ProfileID()); err != nil {
			return git.OperationResult{}, err
		}
	}
	target := root.Abs
	if tc.Identity.WorkerJobID != "" {
		target = cwd
	}
	review := gitReview{tc: tc, boundary: m.Boundary, tool: tool, root: target, keeps: req.Kind == "stash",
		restages: req.Kind == "add", stageChecked: req.Kind == "stage", stagedHere: m.stagedHere(tc, target)}
	req.Review, req.Approved, req.ReviewSaved = review.review, review.approved, review.checkDiscarded
	ctx, historyErr := tools.GitHistoryContext(ctx, tc, cwd)
	if historyErr != nil {
		return git.OperationResult{}, historyErr
	}
	req.BeforeWorktree = m.BeforeWorktree
	result, err = m.Git.Operate(ctx, target, req)
	review.settle(ctx, result)
	if err != nil && !result.Attempted {
		return result, preconditionReject(err, tool)
	}
	for _, path := range result.Paths {
		tc.RecordSourcePath(path, api.NavigationEntryKindFile)
	}
	return result, err
}

// preconditionReject names an unmet Git precondition for the agent; any other
// error stays as it is.
func preconditionReject(err error, tool string) error {
	var precondition *git.OperationError
	if !errors.As(err, &precondition) {
		return err
	}
	data := precondition.Data()
	data["tool"] = tool
	return &toolrejection.ToolReject{Code: precondition.Code(), Data: data}
}
