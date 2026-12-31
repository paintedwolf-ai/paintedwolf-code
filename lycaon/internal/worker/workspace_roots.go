package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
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
		data := map[string]any{
			"job_id":      overlayID,
			"root_status": status,
			"reason":      reason,
		}
		if current, _, err := s.currentFolders(ctx, task); err == nil {
			if equal, recorded, now := workerlane.SameRootSet([]projectroot.RootRef{root}, current); !equal && recorded.ID != "" {
				data["requested_path"] = now.Path
			}
		}
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, s.nameRefusedFolder(ctx, task, root, data))
	}
	current, known, err := s.currentFolders(ctx, task)
	if err != nil {
		return err
	}
	if !known {
		return nil
	}
	if len(current) == 0 {
		return s.reject(ctx, policycode.OverlayPromoteTargetUnavailable, s.nameRefusedFolder(ctx, task, touched[0], map[string]any{
			"job_id":      overlayID,
			"root_status": "unavailable",
		}))
	}
	// Other folders do not affect this result. Only a changed or detached
	// target blocks landing.
	if equal, recorded, now := workerlane.SameRootSet(touched, current); !equal && recorded.ID != "" {
		return s.reject(ctx, policycode.OverlayPromoteTargetMismatch, s.nameRefusedFolder(ctx, task, recorded, map[string]any{
			"job_id":         overlayID,
			"requested_path": now.Path,
		}))
	}
	return nil
}

// nameRefusedFolder adds the folder of a refused landing to data.
func (s *MergeService) nameRefusedFolder(ctx context.Context, task *api.WorkerTask, root projectroot.RootRef, data map[string]any) map[string]any {
	data["path"], data["root_label"] = filepath.Clean(root.Path), workerlane.RootLabel(root)
	FolderOrigins{Projects: s.Projects, DataDir: s.DataDir}.describe(ctx, task.ProjectID, task.ParentSessionID, root, data)
	return data
}

// FolderOrigins tells the project's own folders from the places of worktrees.
type FolderOrigins struct {
	Projects ProjectStore
	DataDir  string
}

// describe adds to data whether root is the project's own folder or the place
// of the chat's worktree, which a new worktree of the same chat takes again.
func (o FolderOrigins) describe(ctx context.Context, projectID, chatID string, root projectroot.RootRef, data map[string]any) {
	if o.Projects == nil || strings.TrimSpace(projectID) == "" {
		return
	}
	p, err := o.Projects.Get(ctx, projectID)
	if err != nil || p == nil {
		slog.WarnContext(ctx, "read the project of a refused folder", "project_id", projectID, "session_id", chatID, "err", err)
		return
	}
	if _, other, _ := workerlane.SameRootSet([]projectroot.RootRef{root}, project.RootRefsFrom(p)); root.ID != "" && other.ID == "" {
		data["project_folder"] = true
		return
	}
	chat := strings.TrimSpace(chatID)
	if chat == "" || strings.TrimSpace(o.DataDir) == "" {
		return
	}
	dir := enginepaths.SessionWorktreeDir(enginepaths.SessionWorktreesRootUnder(o.DataDir), project.PrimaryRootPath(p), chat)
	if projectroot.PathWithinRoot(dir, root.Path) {
		data["chat_worktree"] = true
	}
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

// currentFolders returns where the folders of the task's chat are now, or those
// of its project without a chat. They are not known to a service without either,
// and none are returned for a chat that cannot use its folders.
func (s *MergeService) currentFolders(ctx context.Context, task *api.WorkerTask) ([]projectroot.RootRef, bool, error) {
	if task == nil {
		return nil, false, nil
	}
	if chat := strings.TrimSpace(task.ParentSessionID); chat != "" && s.SessionRoots != nil {
		roots, err := s.SessionRoots(ctx, chat)
		if err != nil {
			slog.WarnContext(ctx, "read the folders of a chat", "session_id", chat, "err", err)
			return nil, true, nil
		}
		return roots, true, nil
	}
	if s.Projects == nil || strings.TrimSpace(task.ProjectID) == "" {
		return nil, false, nil
	}
	p, err := s.Projects.Get(ctx, task.ProjectID)
	if err != nil {
		return nil, false, fmt.Errorf("read the project's folders: %w", err)
	}
	return project.RootRefsFrom(p), true, nil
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
