package git

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitargv"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitlease"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/repochange"
)

// WorktreeEntry is one checkout registration reported by `git worktree list --porcelain -z`.
type WorktreeEntry struct {
	Path        string
	HeadSHA     string
	Branch      string // refs/heads/... trimmed to the short name; empty when detached
	Bare        bool
	Detached    bool
	Locked      bool
	LockReason  string
	Prunable    bool
	PruneReason string
}

// MergeConflictError reports an aborted conflicting merge.
type MergeConflictError struct {
	Paths            []string
	PathsUnavailable bool
}

func (e *MergeConflictError) Error() string {
	if len(e.Paths) == 0 {
		if e.PathsUnavailable {
			return "git merge conflict (conflicting file list unavailable)"
		}
		return "git merge conflict"
	}
	return "git merge conflict: " + strings.Join(e.Paths, ", ")
}

// Code returns the structured reject code for tool/API mapping.
func (e *MergeConflictError) Code() policycode.Code { return policycode.GitMergeConflict }

// AddWorktree creates a linked worktree checkout. An error says with
// fseffect.OutcomeOf whether a part of it can be there.
func (m *gitBranchManager) AddWorktree(ctx context.Context, toplevel, path, branch, baseRef string) error {
	dir, err := absProjectDir(toplevel)
	if err != nil {
		return err
	}
	args, err := worktreeAddArgs(path, branch, baseRef)
	if err != nil {
		return err
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return err
	}
	defer release()
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("worktree path already exists: %s", path)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("worktree path: %w", err)
	}
	effect, finish, err := gitstate.BeginMutation(ctx, dir, gitstate.MutationPaths{})
	if err != nil {
		return err
	}
	defer finish()
	out, code, err := gitexec.Change(effect, dir, args, hermeticOpts(0))
	if err == nil && code != 0 {
		err = fmt.Errorf("git worktree add failed: %s", strings.TrimSpace(string(out)))
	}
	if err != nil {
		return fseffect.WithOutcome(fseffect.PerhapsMade, err)
	}
	notifyRepoChange(effect, dir, repochange.RefsChanged)
	return nil
}

func worktreeAddArgs(path, branch, baseRef string) ([]string, error) {
	branch = strings.TrimSpace(branch)
	baseRef = strings.TrimSpace(baseRef)
	if branch != "" {
		if err := validateGitRef(branch, "branch"); err != nil {
			return nil, err
		}
		if baseRef == "" {
			baseRef = "HEAD"
		}
	}
	if baseRef != "" {
		if err := validateGitRef(baseRef, "base ref"); err != nil {
			return nil, err
		}
	}
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("worktree path must be absolute")
	}
	args := []string{"worktree", "add"}
	if branch != "" {
		args = append(args, "-b", branch)
	}
	args = append(args, gitargv.EndOfOptions, path)
	if baseRef != "" {
		args = append(args, baseRef)
	}
	return args, nil
}

// RemoveWorktree removes a clean linked worktree.
func (m *gitBranchManager) RemoveWorktree(ctx context.Context, toplevel, path string) error {
	dir, err := absProjectDir(toplevel)
	if err != nil {
		return err
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("worktree path is required")
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return err
	}
	defer release()
	effect, finish, err := gitstate.BeginMutation(ctx, dir, gitstate.MutationPaths{})
	if err != nil {
		return err
	}
	defer finish()
	out, code, err := gitexec.Change(effect, dir, []string{"worktree", "remove", gitargv.EndOfOptions, path}, hermeticOpts(0))
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git worktree remove failed: %s", strings.TrimSpace(string(out)))
	}
	notifyRepoChange(effect, dir, repochange.RefsChanged)
	return nil
}

// ListWorktrees returns every worktree registration of the repository.
func (m *gitBranchManager) ListWorktrees(ctx context.Context, toplevel string) ([]WorktreeEntry, error) {
	dir, err := absProjectDir(toplevel)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	diag, code, err := gitexec.RunTo(ctx, dir, []string{"--no-optional-locks", "worktree", "list", "--porcelain", "-z"}, hermeticOpts(0), &buf)
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("git worktree list failed: %s", strings.TrimSpace(string(diag)))
	}
	return parseWorktreePorcelainZ(buf.Bytes()), nil
}

// ErrWorktreeMismatch identifies a checkout that no longer matches its registration.
var ErrWorktreeMismatch = errors.New("worktree registration mismatch")

// WorktreeBranchError is a mismatch by branch alone: the checkout is intact and
// has another branch checked out. Current is empty when HEAD is detached.
type WorktreeBranchError struct{ Current, Want string }

func (e *WorktreeBranchError) Error() string {
	return fmt.Sprintf("worktree branch is %q, want %q", e.Current, e.Want)
}

func (e *WorktreeBranchError) Unwrap() error { return ErrWorktreeMismatch }

// ValidateWorktree confirms a registered branch checkout.
func (m *Manager) ValidateWorktree(ctx context.Context, toplevel, path, branch string) error {
	return validateWorktree(ctx, m, toplevel, path, branch)
}

func validateWorktree(ctx context.Context, m *Manager, toplevel, path, branch string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: worktree path must be absolute", ErrWorktreeMismatch)
	}
	path = filepath.Clean(path)
	if path == "." || !filepath.IsAbs(path) {
		return fmt.Errorf("%w: worktree path must be absolute", ErrWorktreeMismatch)
	}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%w: worktree path: %w", ErrWorktreeMismatch, err)
	}
	if err != nil {
		return fmt.Errorf("worktree path: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: worktree path is not a directory: %s", ErrWorktreeMismatch, path)
	}
	path, err = filepath.EvalSymlinks(path)
	if err != nil {
		return fmt.Errorf("resolve worktree path: %w", err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve worktree path: %w", err)
	}
	path = filepath.Clean(path)
	entries, err := m.ListWorktrees(ctx, toplevel)
	if err != nil {
		return err
	}
	var unread error
	for _, entry := range entries {
		entryPath, resolveErr := filepath.EvalSymlinks(entry.Path)
		if errors.Is(resolveErr, os.ErrNotExist) {
			continue
		}
		if resolveErr != nil {
			unread = resolveErr
			continue
		}
		entryPath, absErr := filepath.Abs(entryPath)
		if absErr != nil {
			unread = absErr
			continue
		}
		if filepath.Clean(entryPath) != path {
			continue
		}
		if strings.TrimSpace(branch) != "" && entry.Branch != branch {
			return &WorktreeBranchError{Current: entry.Branch, Want: branch}
		}
		current, branchErr := m.Branch(ctx, path)
		if branchErr != nil {
			return branchErr
		}
		if strings.TrimSpace(branch) != "" && current != branch {
			return &WorktreeBranchError{Current: current, Want: branch}
		}
		return nil
	}
	if unread != nil {
		return unread
	}
	return fmt.Errorf("%w: worktree is not registered: %s", ErrWorktreeMismatch, path)
}

// RemoveStaleWorktreeRegistration removes only the administrative registration for a missing checkout path,
// leaving all other sibling registrations (including unrelated stale ones) untouched.
func (m *gitBranchManager) RemoveStaleWorktreeRegistration(ctx context.Context, toplevel, targetWorktreePath string) error {
	dir, err := absProjectDir(toplevel)
	if err != nil {
		return err
	}
	targetClean := filepath.Clean(strings.TrimSpace(targetWorktreePath))
	if targetClean == "" || targetClean == "." || !filepath.IsAbs(targetClean) {
		return fmt.Errorf("worktree path must be absolute")
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return err
	}
	defer release()
	if _, statErr := os.Lstat(targetClean); statErr == nil {
		return fmt.Errorf("worktree path still exists: %s", targetClean)
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("stat worktree path: %w", statErr)
	}

	repo, err := gitrepo.Discover(dir)
	if err != nil {
		return fmt.Errorf("%w: %s", err, dir)
	}
	worktreesAdminRoot := repo.WorktreesDir()
	entries, err := os.ReadDir(worktreesAdminRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read git worktrees directory: %w", err)
	}

	targetComparable := comparableMissingWorktreePath(targetClean)
	var stale []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		adminDir := filepath.Join(worktreesAdminRoot, entry.Name())
		rawGitdir, readErr := gitrepo.File(filepath.Join(adminDir, "gitdir")).Read(gitrepo.MaxRefBytes)
		if readErr != nil {
			continue
		}
		gitdirPath := gitLine(rawGitdir)
		if gitdirPath == "" {
			continue
		}
		if !filepath.IsAbs(gitdirPath) {
			gitdirPath = filepath.Join(adminDir, gitdirPath)
		}
		candidatePath := filepath.Clean(filepath.Dir(gitdirPath))
		if candidatePath != targetClean && comparableMissingWorktreePath(candidatePath) != targetComparable {
			continue
		}
		if _, lockErr := os.Lstat(filepath.Join(adminDir, "locked")); lockErr == nil {
			return fmt.Errorf("worktree registration is locked: %s", targetClean)
		}
		if _, statErr := os.Lstat(candidatePath); statErr == nil {
			return fmt.Errorf("worktree path still exists: %s", candidatePath)
		}
		stale = append(stale, adminDir)
	}
	if len(stale) == 0 {
		return nil
	}
	effect, finish, err := gitstate.BeginMutation(ctx, dir, gitstate.MutationPaths{})
	if err != nil {
		return err
	}
	defer finish()
	for _, adminDir := range stale {
		if err := os.RemoveAll(adminDir); err != nil {
			return fmt.Errorf("remove stale worktree registration: %w", err)
		}
	}
	notifyRepoChange(effect, dir, repochange.RefsChanged)
	return nil
}

func comparableMissingWorktreePath(p string) string {
	parent := filepath.Dir(p)
	base := filepath.Base(p)
	if canonParent := gitrepo.CanonicalDir(parent); canonParent != "" {
		return filepath.Join(canonParent, base)
	}
	return filepath.Clean(p)
}

// PruneWorktrees removes stale worktree records.
func (m *gitBranchManager) PruneWorktrees(ctx context.Context, toplevel string) error {
	dir, err := absProjectDir(toplevel)
	if err != nil {
		return err
	}
	release, err := gitlease.Repository(ctx, dir)
	if err != nil {
		return err
	}
	defer release()
	effect, finish, err := gitstate.BeginMutation(ctx, dir, gitstate.MutationPaths{})
	if err != nil {
		return err
	}
	defer finish()
	out, code, err := gitexec.Change(effect, dir, []string{"worktree", "prune", "--expire", "now"}, hermeticOpts(0))
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("git worktree prune failed: %s", strings.TrimSpace(string(out)))
	}
	notifyRepoChange(effect, dir, repochange.RefsChanged)
	return nil
}

// LocalBranchExists distinguishes an absent ref from an execution failure.
func (m *gitBranchManager) LocalBranchExists(ctx context.Context, toplevel, branch string) (bool, error) {
	dir, err := absProjectDir(toplevel)
	if err != nil {
		return false, err
	}
	if err := validateGitRef(branch, "branch"); err != nil {
		return false, err
	}
	out, code, err := gitexec.Run(ctx, dir, []string{"show-ref", "--verify", "--quiet", "refs/heads/" + branch}, hermeticOpts(0))
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		return true, nil
	case 1:
		return false, nil
	default:
		return false, fmt.Errorf("git show-ref failed: %s", strings.TrimSpace(string(out)))
	}
}

func parseWorktreePorcelainZ(out []byte) []WorktreeEntry {
	var entries []WorktreeEntry
	var cur *WorktreeEntry
	flush := func() {
		if cur != nil {
			entries = append(entries, *cur)
			cur = nil
		}
	}
	for _, token := range strings.Split(string(out), "\x00") {
		if token == "" {
			flush()
			continue
		}
		key, value, hasValue := strings.Cut(token, " ")
		switch key {
		case "worktree":
			flush()
			cur = &WorktreeEntry{Path: value}
		case "HEAD":
			if cur != nil {
				cur.HeadSHA = value
			}
		case "branch":
			if cur != nil {
				cur.Branch = strings.TrimPrefix(value, "refs/heads/")
			}
		case "bare":
			if cur != nil {
				cur.Bare = true
			}
		case "detached":
			if cur != nil {
				cur.Detached = true
			}
		case "locked":
			if cur != nil {
				cur.Locked = true
				if hasValue {
					cur.LockReason = value
				}
			}
		case "prunable":
			if cur != nil {
				cur.Prunable = true
				if hasValue {
					cur.PruneReason = value
				}
			}
		}
	}
	flush()
	return entries
}
