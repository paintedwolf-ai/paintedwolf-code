package worker

import (
	"cmp"
	"context"
	"errors"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	folders := ChatFolders{Projects: s.Projects, Sessions: s.SessionRoots, DataDir: s.DataDir}
	refusal, err := folders.refuseTargets(ctx, task, touchedPromoteRoots(roots, effective, hasEffective, paths))
	if err != nil || refusal.data == nil {
		return err
	}
	refusal.data["job_id"] = overlayID
	return s.reject(ctx, refusal.code, refusal.data)
}

// nameMismatch returns reject, the refusal made from cause, with the folder that
// cause names described. Every other refusal is returned as it is.
func (l *WorkerLanes) nameMismatch(ctx context.Context, tctx tools.ToolContext, cause, reject error) error {
	mismatch, ok := errors.AsType[*workerlane.WorkspaceMismatchError](cause)
	if l == nil || !ok || mismatch.Err != nil || mismatch.LaneRoot.Path == "" {
		return reject
	}
	if refusal, ok := errors.AsType[*toolrejection.ToolReject](reject); ok {
		refusal = refusal.Clone()
		l.Folders.describe(ctx, tctx.Identity.ProjectID, tctx.Identity.SessionID, mismatch.LaneRoot, refusal.Data)
		return refusal
	}
	return reject
}

// goneTarget names a folder the result can no longer land in as the reason for
// cause, which kept the result from being compared with its folders.
func (s *MergeService) goneTarget(ctx context.Context, chat ChatResults, task *api.WorkerTask, roots []projectroot.RootRef, cause error) error {
	store, carried, ok, err := session.OpenTaskCheckpointStore(ctx, task, "")
	if err != nil || !ok {
		return cause
	}
	if len(carried.ParentCheckpoints) > 0 {
		line, err := chat.Of(task.ID)
		if err != nil {
			return cause
		}
		for _, id := range line.Checkpoints {
			manifest, err := store.LoadManifest(id)
			if err != nil {
				return cause
			}
			carried.Entries = append(carried.Entries, manifest.Entries...)
		}
	}
	return cmp.Or(s.validatePromoteTargets(ctx, task.ID, task, roots, carried, true, nil), cause)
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
