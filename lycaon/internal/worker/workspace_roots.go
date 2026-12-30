package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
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
	if refs := rootRefsFromTask(task.WorkspaceRoots); len(refs) > 0 {
		return refs
	}
	if strings.TrimSpace(task.ParentSessionID) == "" && projects != nil && strings.TrimSpace(task.ProjectID) != "" {
		if p, err := projects.Get(ctx, task.ProjectID); err == nil && p != nil {
			if refs := project.RootRefsFrom(p); len(refs) > 0 {
				return refs
			}
		}
	}
	path := strings.TrimSpace(task.WorkspacePath)
	rootID := strings.TrimSpace(task.WorkspaceRootID)
	if path == "" || rootID == "" {
		return nil
	}
	return []projectroot.RootRef{{
		ID:        rootID,
		Label:     filepath.Base(filepath.Clean(path)),
		Path:      path,
		IsPrimary: true,
	}}
}

func workerWorkspaceRoots(refs []projectroot.RootRef) ([]api.WorkerJobRoot, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]api.WorkerJobRoot, 0, len(refs))
	for _, r := range refs {
		out = append(out, api.WorkerJobRoot{
			ID:        strings.TrimSpace(r.ID),
			Label:     r.Label,
			Variable:  r.Variable,
			Path:      strings.TrimSpace(r.Path),
			IsPrimary: r.IsPrimary,
			External:  r.External,
			Outside:   r.Outside,
		})
	}
	if err := jobstate.ValidateWorkspaceRoots(out); err != nil {
		return nil, err
	}
	return out, nil
}

func rootRefsFromTask(roots []api.WorkerJobRoot) []projectroot.RootRef {
	if len(roots) == 0 || jobstate.ValidateWorkspaceRoots(roots) != nil {
		return nil
	}
	out := make([]projectroot.RootRef, 0, len(roots))
	for _, r := range roots {
		out = append(out, projectroot.RootRef{
			ID:        strings.TrimSpace(r.ID),
			Label:     r.Label,
			Variable:  r.Variable,
			Path:      strings.TrimSpace(r.Path),
			IsPrimary: r.IsPrimary,
			External:  r.External,
			Outside:   r.Outside,
		})
	}
	return out
}

func effectivePromoteManifest(
	s *MergeService,
	ctx context.Context,
	task *api.WorkerTask,
	roots []projectroot.RootRef,
	checkpointID string,
) (checkpoint.Manifest, bool, error) {
	if task == nil {
		return checkpoint.Manifest{}, false, nil
	}
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(ctx, task, checkpointID)
	if err != nil || !hasCP {
		return checkpoint.Manifest{}, false, err
	}
	if len(manifest.ParentCheckpoints) == 0 || s == nil || s.Workspace == nil {
		return manifest, true, nil
	}
	coordinator, err := s.Workspace.CheckpointCoordinator()
	if err != nil {
		return checkpoint.Manifest{}, false, err
	}
	targetRoots, _, err := session.TargetRootsForTaskCheckpoint(task, roots, manifest)
	if err != nil {
		return checkpoint.Manifest{}, false, err
	}
	effective, err := coordinator.EffectiveManifest(ctx, manifest.CheckpointID, targetRoots)
	if err != nil {
		return checkpoint.Manifest{}, false, err
	}
	return effective, true, nil
}

func (s *MergeService) validatePromoteTargets(
	ctx context.Context,
	overlayID string,
	task *api.WorkerTask,
	roots []projectroot.RootRef,
	checkpointID string,
	paths []string,
) error {
	effective, hasEffective, err := effectivePromoteManifest(s, ctx, task, roots, checkpointID)
	if err != nil {
		return err
	}
	touched := touchedPromoteRoots(roots, effective, hasEffective, paths)
	if len(touched) == 0 {
		return nil
	}
	for _, r := range touched {
		target := strings.TrimSpace(r.Path)
		if target == "" {
			continue
		}
		st, err := os.Stat(target)
		if err != nil {
			status, reason := "inaccessible", err.Error()
			if errors.Is(err, os.ErrNotExist) {
				status, reason = "missing", ""
			}
			return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
				"job_id":      overlayID,
				"path":        target,
				"root_label":  workerlane.RootLabel(r),
				"root_status": status,
				"reason":      reason,
			})
		}
		if !st.IsDir() {
			return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
				"job_id":      overlayID,
				"path":        target,
				"root_label":  workerlane.RootLabel(r),
				"root_status": "not a directory",
			})
		}
	}
	if task == nil || len(task.WorkspaceRoots) > 0 || strings.TrimSpace(task.ParentSessionID) == "" || s.SessionRoots == nil {
		return nil
	}
	chatRoots, err := s.SessionRoots(ctx, task.ParentSessionID)
	if err != nil {
		touchedPath, touchedLabel := workerlane.FirstNonOutsideRoot(touched)
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
			"job_id":      overlayID,
			"path":        touchedPath,
			"root_label":  touchedLabel,
			"root_status": "unavailable",
			"reason":      err.Error(),
		})
	}
	if len(chatRoots) == 0 {
		touchedPath, touchedLabel := workerlane.FirstNonOutsideRoot(touched)
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
			"job_id":      overlayID,
			"path":        touchedPath,
			"root_label":  touchedLabel,
			"root_status": "unavailable",
			"reason":      "chat has no resolved workspace folders",
		})
	}
	if mismatch, currentPath, ok := firstPromoteRootMismatch(touched, chatRoots); ok {
		reason := "that folder is no longer attached to this chat"
		if currentPath != "" {
			reason = fmt.Sprintf("chat currently points to %q instead", currentPath)
		}
		return s.reject(ctx, policycode.OverlayPromoteTargetMismatch, map[string]any{
			"job_id":     overlayID,
			"path":       filepath.Clean(strings.TrimSpace(mismatch.Path)),
			"root_label": workerlane.RootLabel(mismatch),
			"reason":     reason,
		})
	}
	return nil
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
	return filepath.Clean(strings.TrimSpace(r.Path))
}

func firstPromoteRootMismatch(touched, current []projectroot.RootRef) (projectroot.RootRef, string, bool) {
	byID := make(map[string]string, len(current))
	for _, r := range current {
		if !r.Outside && strings.TrimSpace(r.ID) != "" && strings.TrimSpace(r.Path) != "" {
			byID[r.ID] = workerlane.CanonicalRootPath(r.Path)
		}
	}
	for _, r := range touched {
		if r.Outside || strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Path) == "" {
			continue
		}
		want, ok := byID[r.ID]
		if !ok {
			return r, "", true
		}
		if workerlane.CanonicalRootPath(r.Path) != want {
			return r, want, true
		}
	}
	return projectroot.RootRef{}, "", false
}
