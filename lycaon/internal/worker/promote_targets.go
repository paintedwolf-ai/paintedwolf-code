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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/pkg/api"
)

func (s *MergeService) effectivePromoteManifest(
	ctx context.Context,
	task *api.WorkerTask,
	roots []projectroot.RootRef,
	checkpointID string,
) (checkpoint.Manifest, bool, error) {
	if task == nil {
		return checkpoint.Manifest{}, false, nil
	}
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(task, checkpointID)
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
	effective, hasEffective, err := s.effectivePromoteManifest(ctx, task, roots, checkpointID)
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
				"root_label":  promoteRootLabel(r),
				"root_status": status,
				"reason":      reason,
			})
		}
		if !st.IsDir() {
			return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
				"job_id":      overlayID,
				"path":        target,
				"root_label":  promoteRootLabel(r),
				"root_status": "not a directory",
			})
		}
	}
	if task == nil || len(task.WorkspaceRoots) > 0 || strings.TrimSpace(task.ParentSessionID) == "" || s.SessionRoots == nil {
		return nil
	}
	chatRoots, err := s.SessionRoots(ctx, task.ParentSessionID)
	if err != nil {
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
			"job_id":      overlayID,
			"path":        firstNonOutsideRootPath(touched),
			"root_label":  promoteRootLabel(touched[0]),
			"root_status": "unavailable",
			"reason":      err.Error(),
		})
	}
	if len(chatRoots) == 0 {
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, map[string]any{
			"job_id":      overlayID,
			"path":        firstNonOutsideRootPath(touched),
			"root_label":  promoteRootLabel(touched[0]),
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
			"root_label": promoteRootLabel(mismatch),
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

func promoteRootLabel(r projectroot.RootRef) string {
	if label := strings.TrimSpace(r.Label); label != "" {
		return label
	}
	if id := strings.TrimSpace(r.ID); id != "" {
		return id
	}
	if p := strings.TrimSpace(r.Path); p != "" {
		return filepath.Base(filepath.Clean(p))
	}
	return ""
}

func firstNonOutsideRootPath(roots []projectroot.RootRef) string {
	for _, r := range roots {
		if !r.Outside && strings.TrimSpace(r.Path) != "" {
			return filepath.Clean(r.Path)
		}
	}
	return ""
}

func firstPromoteRootMismatch(touched, current []projectroot.RootRef) (projectroot.RootRef, string, bool) {
	byID := make(map[string]string, len(current))
	for _, r := range current {
		if !r.Outside && strings.TrimSpace(r.ID) != "" && strings.TrimSpace(r.Path) != "" {
			byID[r.ID] = canonicalPromotePath(r.Path)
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
		if canonicalPromotePath(r.Path) != want {
			return r, want, true
		}
	}
	return projectroot.RootRef{}, "", false
}

func canonicalPromotePath(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}
