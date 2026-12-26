package privategit

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

// GitExecutor executes host repository operations against a view's private Git state and syncs
// working-tree mutations. It never reaches a remote: Git refuses every transport it runs.
type GitExecutor struct {
	mgr    *Manager
	viewID string
}

// NewGitExecutor constructs a GitExecutor for viewID.
func NewGitExecutor(mgr *Manager, viewID string) *GitExecutor {
	return &GitExecutor{mgr: mgr, viewID: viewID}
}

// Run executes a Git command in repoRel ("." for primary repo or submodule path) within the view.
func (e *GitExecutor) Run(ctx context.Context, repoRel string, args ...string) (string, error) {
	return executeViewGitCommand(ctx, e, repoRel, args)
}

func executeViewGitCommand(
	ctx context.Context,
	e *GitExecutor,
	repoRel string,
	args []string,
) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("privategit: git subcommand is required")
	}
	view, err := getManagedView(e.mgr, e.viewID)
	if err != nil {
		return "", err
	}
	if !view.materialized {
		if err := verifyActiveMountedView(e.mgr, view, "", ""); err != nil {
			return "", err
		}
	}
	repoRel = cleanSlashRel(repoRel)
	gitRel := ".git"
	if repoRel != "." {
		gitRel = repoRel + "/.git"
	}
	if _, err := e.mgr.InterceptGitAccess(e.viewID, layeredfs.QualifiedPath{ //nolint:contextcheck // View access checks are bounded local lookups with no context to honour.
		RootID: view.rootID,
		Rel:    gitRel,
	}, true); err != nil {
		return "", err
	}

	targetWT := view.worktreeDir
	if repoRel != "." {
		targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
	}

	privGitDir, _ := readyPrivateGitDir(e.mgr, e.viewID, repoRel) //nolint:contextcheck // The repository check runs once per process and is not this call's work.
	if privGitDir == "" {
		privGitDir = filepath.Join(targetWT, ".git")
	}

	if err := prepareViewRepositories(e.mgr, view); err != nil {
		return "", err
	}
	if err := syncCoreOverlayToWorktree(view); err != nil {
		return "", err
	}
	beforeTree := captureWorktreeMutationBaseline(view, targetWT)
	execDir := targetWT
	execArgs := args
	if privGitDir != filepath.Join(targetWT, ".git") {
		execDir = filepath.Dir(privGitDir)
		_, _, _ = gitexec.Run(ctx, execDir, []string{"-C", targetWT, "--git-dir=" + privGitDir, "--work-tree=" + targetWT, "update-index", "-q", "--refresh"}, gitexec.Opts{
			Profile: gitexec.ProfileHermetic,
		})
		execArgs = append([]string{"-C", targetWT, "--git-dir=" + privGitDir, "--work-tree=" + targetWT}, args...)
	}
	privObjDir := filepath.Join(privGitDir, "objects")
	beforeObjBytes := measureDirBytes(privObjDir)

	out, code, runErr := gitexec.Run(ctx, execDir, execArgs, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Offline: true,
		Identity: &gitexec.Identity{
			Name:      "Painted Wolf Worker",
			Email:     "worker@paintedwolf.dev",
			Timestamp: time.Now(),
		},
		ExtraConfig: []string{
			"repack.writeBitmaps=false",
			"gc.auto=0",
		},
	})

	afterObjBytes := measureDirBytes(privObjDir)
	if afterObjBytes > beforeObjBytes {
		e.mgr.store.RecordPrivateWriteBytes(afterObjBytes - beforeObjBytes)
	}

	if runErr != nil || code != 0 {
		return string(out), fmt.Errorf("git %v failed (exit %d): %w: %s", args, code, runErr, strings.TrimSpace(string(out)))
	}

	syncErr := syncWorktreeMutationsToCore(view, repoRel, beforeTree)
	retainErr := retainNewPrivateObjects(ctx, e.mgr, view, repoRel)
	if err := errors.Join(syncErr, retainErr); err != nil {
		return string(out), err
	}
	return string(out), nil
}

func measureDirBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil //nolint:nilerr // The size is an estimate; an entry it cannot read adds nothing.
		}
		if info, iErr := d.Info(); iErr == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}
