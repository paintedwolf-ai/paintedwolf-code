package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskRootRefs returns a worker's captured or attached roots.
// Jobs belonging to a chat use the folders recorded at job creation (which already
// reflect any chat worktree binding) and never fall back to the project's registered
// folders.
func TaskRootRefs(ctx context.Context, task *api.WorkerTask, projects ProjectStore) []projectroot.RootRef {
	if task == nil {
		return nil
	}
	if branchRoot := strings.TrimSpace(task.WorkspaceRoot); branchRoot != "" {
		// The recorded topology outlives the tree, which retention may reclaim.
		roots, err := workspace.LoadBranchRoots(branchRoot)
		if err != nil {
			return nil
		}
		return roots
	}
	saved := task.WorkspaceRoots
	if len(saved) == 0 && strings.TrimSpace(task.ParentSessionID) == "" && projects != nil && strings.TrimSpace(task.ProjectID) != "" {
		p, err := projects.Get(ctx, task.ProjectID)
		if err != nil || p == nil {
			return nil
		}
		return projectroot.WithPrimary(project.RootRefsFrom(p), task.WorkspaceRootID)
	}
	if len(saved) == 0 {
		saved = []api.WorkerJobRoot{{
			ID:        task.WorkspaceRootID,
			Label:     filepath.Base(filepath.Clean(task.WorkspacePath)),
			Path:      task.WorkspacePath,
			IsPrimary: true,
		}}
	}
	if jobstate.ValidateWorkspaceRoots(saved) != nil {
		return nil
	}
	return jobstate.RootRefs(saved)
}

func workerWorkspaceRoots(refs []projectroot.RootRef) ([]api.WorkerJobRoot, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]api.WorkerJobRoot, 0, len(refs))
	for _, r := range refs {
		out = append(out, api.WorkerJobRoot(r))
	}
	if err := jobstate.ValidateWorkspaceRoots(out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *MergeService) validatePromoteTargets(
	ctx context.Context,
	overlayID string,
	task *api.WorkerTask,
	roots []projectroot.RootRef,
	effective checkpoint.Manifest,
	hasEffective bool,
	paths []string,
) error {
	touched := touchedPromoteRoots(roots, effective, hasEffective, paths)
	if len(touched) == 0 {
		return nil
	}
	if root, err := workerlane.CheckFolders(touched); err != nil {
		status, reason := "inaccessible", err.Error()
		switch {
		case errors.Is(err, os.ErrNotExist):
			status, reason = "missing", ""
		case errors.Is(err, projectroot.ErrInvalidRootSet):
			status, reason = "not a directory", ""
		}
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
			"job_id":      overlayID,
			"path":        root.Path,
			"root_label":  workerlane.RootLabel(root),
			"root_status": status,
			"reason":      reason,
		})
	}
	if task != nil && len(task.WorkspaceRoots) > 0 {
		return s.refuseMovedTargets(ctx, overlayID, task, touched)
	}
	if task == nil || strings.TrimSpace(task.ParentSessionID) == "" || s.SessionRoots == nil {
		return nil
	}
	chatRoots, err := s.SessionRoots(ctx, task.ParentSessionID)
	if err != nil || len(chatRoots) == 0 {
		touchedPath, touchedLabel := workerlane.FirstNonOutsideRoot(touched)
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
			"job_id":      overlayID,
			"path":        touchedPath,
			"root_label":  touchedLabel,
			"root_status": "unavailable",
		})
	}
	// Extra chat folders do not affect this result. Only a changed or
	// detached target from the touched set blocks landing.
	if equal, mismatch, current := workerlane.SameRootSet(touched, chatRoots); !equal && mismatch.ID != "" {
		return s.rejectTargetMismatch(ctx, overlayID, mismatch, current)
	}
	return nil
}

func (s *MergeService) rejectTargetMismatch(ctx context.Context, overlayID string, recorded, current projectroot.RootRef) error {
	return s.reject(ctx, policycode.OverlayPromoteTargetMismatch, map[string]any{
		"job_id":         overlayID,
		"path":           filepath.Clean(recorded.Path),
		"root_label":     workerlane.RootLabel(recorded),
		"requested_path": current.Path,
	})
}

// refuseMovedTargets refuses a landing in a place that is no longer the folder
// the job recorded: the project's own folder of that ID, or the same place in a
// worktree of its repository.
func (s *MergeService) refuseMovedTargets(ctx context.Context, overlayID string, task *api.WorkerTask, touched []projectroot.RootRef) error {
	if s.Projects == nil || strings.TrimSpace(task.ProjectID) == "" {
		return nil
	}
	p, err := s.Projects.Get(ctx, task.ProjectID)
	if err != nil {
		return fmt.Errorf("read the project's folders: %w", err)
	}
	attached := project.RootRefsFrom(p)
	for _, recorded := range touched {
		current, ok := projectroot.RootRefByID(attached, recorded.ID)
		if !ok || !holdsFolder(current, recorded.Path) {
			return s.rejectTargetMismatch(ctx, overlayID, recorded, current)
		}
	}
	return nil
}

func holdsFolder(folder projectroot.RootRef, place string) bool {
	if fspath.CanonicalPath(folder.Path) == fspath.CanonicalPath(place) {
		return true
	}
	own, err := gitrepo.Discover(folder.Path)
	if err != nil {
		return false
	}
	other, err := gitrepo.Discover(place)
	if err != nil || own.CommonDir == "" || fspath.CanonicalPath(own.CommonDir) != fspath.CanonicalPath(other.CommonDir) {
		return false
	}
	projected, ok := gitrepo.ProjectSubtree(own.Root, other.Root, folder.Path)
	return ok && fspath.CanonicalPath(projected) == fspath.CanonicalPath(place)
}

// touchedPromoteRoots returns the non-outside roots that receive file changes
// or Git ref imports. For checkpointed tasks (including stacked checkpoints),
// the effective manifest's AffectedRootIDs is the single source of truth shared
// with promotion apply; non-checkpointed tasks fall back to paths.
func touchedPromoteRoots(
	roots []projectroot.RootRef,
	effective checkpoint.Manifest,
	hasEffective bool,
	paths []string,
) []projectroot.RootRef {
	if len(roots) == 0 {
		return nil
	}
	byID := make(map[string]projectroot.RootRef, len(roots))
	var primary, firstNonOutside projectroot.RootRef
	for _, r := range roots {
		if r.Outside || strings.TrimSpace(r.Path) == "" {
			continue
		}
		if id := strings.TrimSpace(r.ID); id != "" {
			byID[id] = r
		}
		if r.IsPrimary && primary.Path == "" {
			primary = r
		}
		if firstNonOutside.Path == "" {
			firstNonOutside = r
		}
	}
	if primary.Path == "" {
		primary = firstNonOutside
	}
	touchedKeys := make(map[string]struct{}, len(roots))
	mark := func(r projectroot.RootRef) {
		if r.Outside || strings.TrimSpace(r.Path) == "" {
			return
		}
		touchedKeys[promoteRootKey(r)] = struct{}{}
	}
	if hasEffective {
		for _, rootID := range effective.AffectedRootIDs(strings.TrimSpace(primary.ID)) {
			if r, ok := byID[rootID]; ok {
				mark(r)
			}
		}
	}
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if len(roots) == 1 {
			mark(roots[0])
			continue
		}
		if root, _, ok := projectroot.ParseBaselinePath(roots, p); ok {
			mark(root)
		} else if primary.Path != "" {
			mark(primary)
		}
	}
	if len(touchedKeys) == 0 {
		return nil
	}
	out := make([]projectroot.RootRef, 0, len(touchedKeys))
	for _, r := range roots {
		if r.Outside || strings.TrimSpace(r.Path) == "" {
			continue
		}
		if _, ok := touchedKeys[promoteRootKey(r)]; ok {
			out = append(out, r)
		}
	}
	return out
}

func promoteRootKey(r projectroot.RootRef) string {
	if id := strings.TrimSpace(r.ID); id != "" {
		return id
	}
	return filepath.Clean(r.Path)
}
