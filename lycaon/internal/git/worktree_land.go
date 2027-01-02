package git

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/repochange"
)

// WorktreeLandRequest identifies both checkouts and their expected branches.
type WorktreeLandRequest struct {
	BaseDir, BaseBranch  string
	WorktreePath, Branch string
}

// WorktreeLandError is a land that did not happen.
type WorktreeLandError struct {
	Reason        string
	CurrentBranch string
	// Output is what Git said when it did not make the merge.
	Output string
}

// GitLine is the last line of what Git said.
func (e *WorktreeLandError) GitLine() string { return strings.TrimSpace(tailLines(e.Output, 1)) }

func (e *WorktreeLandError) Error() string {
	if e.Output != "" {
		return "worktree land blocked: " + e.Reason + ": " + e.Output
	}
	return "worktree land blocked: " + e.Reason
}

// LandWorktree validates and merges under the repository lease.
// Zero commits means the source is already contained in the base.
func (m *Manager) LandWorktree(ctx context.Context, req WorktreeLandRequest) (int, error) {
	dir, err := absProjectDir(req.BaseDir)
	if err != nil {
		return 0, err
	}
	req.BaseDir = dir
	if err := validateGitRef(req.BaseBranch, "base branch"); err != nil {
		return 0, err
	}
	if err := validateGitRef(req.Branch, "branch"); err != nil {
		return 0, err
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return 0, err
	}
	defer release()
	if err := validateLandWorktrees(ctx, m, req); err != nil {
		return 0, err
	}
	source, err := ReadHeadSHA(req.WorktreePath)
	if err != nil {
		return 0, err
	}
	ahead, _, err := m.AheadBehindRefs(ctx, dir, "refs/heads/"+req.BaseBranch, source)
	if err != nil || ahead == 0 {
		return 0, err
	}
	writes, err := mergeWrites(ctx, dir, source)
	if err != nil {
		return 0, err
	}
	if err := refuseReplacingIgnored(ctx, dir, writes); err != nil {
		return 0, err
	}
	effect, finish, err := gitstate.BeginMutation(ctx, dir, gitstate.MutationPaths{})
	if err != nil {
		return 0, err
	}
	defer finish()
	message := fmt.Sprintf("Merge %s into %s", req.Branch, req.BaseBranch)
	if err := mergeCommit(effect, dir, source, message); err != nil {
		return 0, err
	}
	notifyRepoChange(effect, dir, repochange.HeadMoved)
	return ahead, nil
}

func validateLandWorktrees(ctx context.Context, m *Manager, req WorktreeLandRequest) error {
	if err := m.ValidateWorktree(ctx, req.BaseDir, req.WorktreePath, req.Branch); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, ok := errors.AsType[*WorktreeBranchError](err); ok {
			return err
		}
		return &WorktreeLandError{Reason: "worktree_stale"}
	}
	st, err := m.Status(ctx, req.WorktreePath)
	if err != nil {
		return err
	}
	if st.Dirty {
		return &WorktreeLandError{Reason: "worktree_dirty"}
	}
	exists, err := m.LocalBranchExists(ctx, req.BaseDir, req.BaseBranch)
	if err != nil {
		return err
	}
	if !exists {
		return &WorktreeLandError{Reason: "base_branch_missing"}
	}
	if err := m.ValidateWorktree(ctx, req.BaseDir, req.BaseDir, ""); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &WorktreeLandError{Reason: "base_missing"}
	}
	current, err := m.Branch(ctx, req.BaseDir)
	if err != nil {
		return err
	}
	if current != req.BaseBranch {
		return &WorktreeLandError{Reason: "base_on_other_branch", CurrentBranch: current}
	}
	st, err = m.Status(ctx, req.BaseDir)
	if err != nil {
		return err
	}
	if st.Dirty {
		return &WorktreeLandError{Reason: "base_dirty"}
	}
	return nil
}

// mergeCommit merges source into the checkout. A merge that Git ends itself
// leaves the checkout as it was; one cut off by the time limit before Git
// recorded it can leave files changed.
// The caller holds the repository lease and has validated both checkouts.
func mergeCommit(effect gitstate.Effect, dir, source, message string) error {
	identity := commitIdentity(effect, dir)
	opts := gitexec.Opts{Profile: gitexec.ProfileHermetic, Identity: &identity}
	out, code, err := gitexec.Change(effect, dir, []string{"merge", "--no-ff", "--no-edit", "-m", message, gitargv.EndOfOptions, source}, opts)
	if err == nil && code == 0 {
		return nil
	}
	if err == nil {
		err = &WorktreeLandError{Reason: "merge_failed", Output: strings.TrimSpace(string(out))}
	}
	return abortFailedMerge(effect, dir, err)
}

func splitNullTerminatedPaths(raw []byte) []string {
	if len(raw) == 0 {
		return nil
	}
	parts := strings.Split(string(raw), "\x00")
	paths := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		paths = append(paths, p)
	}
	return paths
}

// abortFailedMerge takes back a merge that Git left open and reports its
// conflicts, or the failure when there are none. A merge Git had not recorded
// yet has nothing to take back.
func abortFailedMerge(effect gitstate.Effect, dir string, failure error) error {
	state, err := readRepositoryMetadata(effect, dir)
	if err != nil {
		return errors.Join(failure, fmt.Errorf("read merge state: %w", err))
	}
	if state.MergeHead == "" {
		return failure
	}
	conflicts, conflictsErr := gitPaths(effect, dir, "diff", "--name-only", "--diff-filter=U", "-z", "--")
	if conflictsErr != nil {
		failure = errors.Join(failure, fmt.Errorf("read merge conflicts: %w", conflictsErr))
	}
	out, code, err := gitexec.Change(effect, dir, []string{"merge", "--abort"}, hermeticOpts(0))
	if err != nil {
		return errors.Join(failure, fmt.Errorf("git merge --abort: %w", err))
	}
	if code != 0 {
		return errors.Join(failure, fmt.Errorf("git merge --abort failed: %s", strings.TrimSpace(string(out))))
	}
	if len(conflicts) > 0 || conflictsErr != nil {
		return &MergeConflictError{Paths: conflicts, PathsUnavailable: conflictsErr != nil}
	}
	return failure
}

// AheadBehindRefs counts commits unique to head and base.
func (m *Manager) AheadBehindRefs(ctx context.Context, dir, base, head string) (ahead, behind int, err error) {
	return aheadBehindRefs(ctx, dir, base, head)
}

func aheadBehindRefs(ctx context.Context, dir, base, head string) (ahead, behind int, err error) {
	cwd, err := absProjectDir(dir)
	if err != nil {
		return 0, 0, err
	}
	if err := validateGitRef(base, "base"); err != nil {
		return 0, 0, err
	}
	if err := validateGitRef(head, "head"); err != nil {
		return 0, 0, err
	}
	out, code, err := gitexec.Run(ctx, cwd, []string{"rev-list", "--left-right", "--count", base + "..." + head}, hermeticOpts(0))
	if err != nil {
		return 0, 0, err
	}
	if code != 0 {
		return 0, 0, fmt.Errorf("git rev-list failed: %s", strings.TrimSpace(string(out)))
	}
	fields := strings.Fields(strings.TrimSpace(string(out)))
	if len(fields) != 2 {
		return 0, 0, fmt.Errorf("unexpected rev-list output: %q", string(out))
	}
	behind, err = strconv.Atoi(fields[0])
	if err != nil {
		return 0, 0, fmt.Errorf("parse behind count %q: %w", fields[0], err)
	}
	ahead, err = strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, fmt.Errorf("parse ahead count %q: %w", fields[1], err)
	}
	return ahead, behind, nil
}
