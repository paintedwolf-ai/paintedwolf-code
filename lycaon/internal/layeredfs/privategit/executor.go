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
)

// GitExecutor executes host repository operations against a view's private Git state offline.
// It never reaches a remote: Git refuses every transport it runs.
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
	return executeViewGitCommand(ctx, e, repoRel, nil, args)
}

// RunWithInput executes a Git command with stdin data in repoRel within the view.
func (e *GitExecutor) RunWithInput(ctx context.Context, repoRel string, input []byte, args ...string) (string, error) {
	return executeViewGitCommand(ctx, e, repoRel, input, args)
}

func executeViewGitCommand(
	ctx context.Context,
	e *GitExecutor,
	repoRel string,
	input []byte,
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
	if err := openForHost(ctx, e.mgr, view, repoRel); err != nil {
		return "", err
	}

	targetWT := view.worktreeDir
	if repoRel != "." {
		targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
	}

	privGitDir, err := readyPrivateGitDir(ctx, e.mgr, e.viewID, repoRel)
	if err != nil {
		return "", err
	}

	if err := syncViewGitOverlay(view); err != nil {
		return "", err
	}
	execDir := targetWT
	execArgs := args
	if privGitDir != filepath.Join(targetWT, ".git") {
		execDir = filepath.Dir(privGitDir)
		execArgs = append([]string{"-C", targetWT, "--git-dir=" + privGitDir, "--work-tree=" + targetWT}, args...)
	}
	privObjDir := filepath.Join(privGitDir, "objects")
	beforeObjBytes := measureDirBytes(privObjDir)

	out, code, runErr := gitexec.Run(ctx, execDir, execArgs, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Offline: true,
		Input:   input,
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

	// A failed operation can still have updated refs or the index.
	if runErr != nil || code != 0 {
		runErr = fmt.Errorf("git %v failed (exit %d): %w: %s", args, code, runErr, strings.TrimSpace(string(out)))
	}
	return string(out), errors.Join(runErr, retainNewPrivateObjects(context.WithoutCancel(ctx), e.mgr, view, repoRel))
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
