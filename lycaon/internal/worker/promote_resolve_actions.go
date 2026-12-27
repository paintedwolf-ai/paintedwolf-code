package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

type promoteMutation struct {
	path           string
	rootID         string
	original       []byte
	originalExists bool
	originalMode   os.FileMode
	target         []byte
	targetExists   bool
	// notFile means that a side is a folder or a link, which only a checkpoint can land.
	notFile bool
	live    *liveLanding
}

func preparePromoteResolutions(ctx context.Context, work promoteWork, paths []string, byPath map[string]api.WorkerPromoteResolution) ([]promoteMutation, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	task := work.task
	promote := PromoteRootsForTask(task, work.roots)
	var store *checkpoint.Store
	var entries map[string]checkpoint.ManifestEntry
	if work.checkpointID != "" {
		s, manifest, _, err := session.OpenTaskCheckpointStore(ctx, task, work.checkpointID)
		if err != nil {
			return nil, err
		}
		store = s
		entries = make(map[string]checkpoint.ManifestEntry, len(manifest.Entries))
		for _, entry := range manifest.Entries {
			entries[session.QualifyCheckpointPath(entry.Path, work.roots)] = entry
		}
	}
	plans := make([]promoteMutation, 0, len(paths))
	for _, path := range paths {
		res, ok := byPath[path]
		if !ok {
			return nil, fmt.Errorf("promote resolution missing for %q", path)
		}
		plan, mutates, err := preparePromoteResolution(ctx, promote, task, res, store, entries[path])
		if err != nil {
			return nil, err
		}
		if mutates {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func preparePromoteResolution(ctx context.Context, promote PromoteRoots, task *api.WorkerTask, res api.WorkerPromoteResolution, store *checkpoint.Store, entry checkpoint.ManifestEntry) (promoteMutation, bool, error) {
	path := res.Path
	if path == "" {
		return promoteMutation{}, false, nil
	}
	action := api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action)))
	if action == api.WorkerPromoteResolutionActionDrop || action == api.WorkerPromoteResolutionActionKeepOurs {
		return promoteMutation{}, false, nil
	}
	identity, err := promote.locateIdentity(task, path)
	if err != nil {
		return promoteMutation{}, false, err
	}
	project, err := promote.observeProject(task, identity)
	// Only the checkpoint can decide whether a non-file or a parent
	// replaced by a directory can receive this choice. No text comes
	// from behind a link, including for a manual replacement.
	special := store != nil && errors.Is(err, errNotRegular)
	if special {
		err = nil
	}
	if err != nil {
		return promoteMutation{}, false, err
	}
	if store != nil && action == api.WorkerPromoteResolutionActionKeepTheirs {
		if entry.Path.RootID == "" {
			return promoteMutation{}, false, fmt.Errorf("no checkpoint entry for %q", path)
		}
		if special || !entry.Deleted && entry.Kind != layeredfs.EntryAbsent && entry.Kind != layeredfs.EntryRegular {
			return promoteMutation{path: path, rootID: identity.RootID, notFile: true}, true, nil
		}
	}
	original, originalExists, originalMode := project.content, project.exists, project.mode
	plan := promoteMutation{
		path: path, rootID: identity.RootID, notFile: special, original: original, originalExists: originalExists, originalMode: originalMode, targetExists: true,
	}
	var baseline *workspacebaseline.Reader
	if store == nil {
		if task.WorkspaceBaselinePath != "" {
			baseline, err = workspacebaseline.Open(ctx, task.WorkspaceBaselinePath, workspacebaseline.ContentStore(task.WorkspaceBaselinePath))
			if err != nil {
				return promoteMutation{}, false, err
			}
			defer func() { _ = baseline.Close() }()
		}
		choice := checkpoint.ResolutionManualBytes
		if action == api.WorkerPromoteResolutionActionKeepTheirs {
			choice = checkpoint.ResolutionApplyWorker
		}
		plan.live, err = observeLiveLanding(ctx, promote, identity, project, baseline, path, choice)
		if err != nil {
			return promoteMutation{}, false, err
		}
	}
	switch action {
	case api.WorkerPromoteResolutionActionKeepTheirs:
		if store == nil {
			plan.target, plan.targetExists = plan.live.worker.content, plan.live.worker.exists
			if baseline != nil && plan.targetExists && project.exists {
				v := assessFileContent(ctx, path, baseline, project, plan.live, plan.target, true)
				if v.unread {
					return promoteMutation{}, false, fmt.Errorf("cannot read merge inputs for %q", path)
				}
				if !v.isConflict && !v.noop {
					plan.target, err = textfile.EncodeBounded(v.merged, v.encoding, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
				}
			}
		} else if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
			plan.targetExists = false
		} else {
			plan.target, err = store.ReadBlob(entry.Final.SHA256)
		}
	case "", api.WorkerPromoteResolutionActionKeepBoth:
		plan.target, err = resolvedPrimaryBytes(original, originalExists, path, res)
	default:
		err = fmt.Errorf("unknown promote resolution action %q for %q", action, path)
	}
	if err != nil {
		return promoteMutation{}, false, err
	}
	return plan, true, nil
}

// checkpointChoices states resolutions as choices for the checkpoint's own changes.
func checkpointChoices(paths []string, byPath map[string]api.WorkerPromoteResolution, plans []promoteMutation) map[string]checkpoint.ConflictResolution {
	written := make(map[string]promoteMutation, len(plans))
	for _, plan := range plans {
		written[plan.path] = plan
	}
	choices := make(map[string]checkpoint.ConflictResolution, len(paths))
	for _, path := range paths {
		choice := checkpoint.ConflictResolution{Choice: checkpoint.ResolutionKeepTarget}
		if plan, writes := written[path]; writes {
			choice = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionManualBytes, ManualBytes: plan.target}
			if api.WorkerPromoteResolutionAction(strings.TrimSpace(string(byPath[path].Action))) == api.WorkerPromoteResolutionActionKeepTheirs {
				choice = checkpoint.ConflictResolution{Choice: checkpoint.ResolutionApplyWorker}
			}
		}
		choices[path] = choice
	}
	return choices
}

func resolvedPrimaryBytes(original []byte, originalExists bool, path string, res api.WorkerPromoteResolution) ([]byte, error) {
	if len(res.Hunks) > 0 {
		if !originalExists {
			return nil, fmt.Errorf("hunk resolution for %q requires an existing primary file", path)
		}
		return applyHunkResolutionsToBytes(original, path, res.Hunks)
	}
	if strings.TrimSpace(res.Content) == "" {
		return nil, fmt.Errorf("keep_both for %q needs merged content or hunks; choose keep_theirs, keep_ours, or drop for an overlapping edit", path)
	}
	encoding := textfile.UTF8
	if originalExists {
		doc, _, err := textfile.Open(original, resolvedTextLimits(original))
		if err != nil {
			return nil, err
		}
		encoding = doc.Encoding()
	}
	return textfile.EncodeBounded(res.Content, encoding, resolvedTextLimits(original))
}

// resolvedTextLimits leaves room for the project's file, whatever its size, and
// for what a resolution adds to it.
func resolvedTextLimits(original []byte) textfile.Limits {
	return textfile.LimitsForRaw(int64(len(original)) + promoteConflictMaxFileBytes)
}

func applyHunkResolutionsToBytes(data []byte, path string, hunks []api.WorkerPromoteHunkResolution) ([]byte, error) {
	doc, _, err := textfile.Open(data, resolvedTextLimits(data))
	if err != nil {
		return nil, err
	}
	lines := splitMergeLines(doc.Text())
	normalized := append([]api.WorkerPromoteHunkResolution(nil), hunks...)
	sort.SliceStable(normalized, func(i, j int) bool {
		return normalized[i].StartLine < normalized[j].StartLine
	})
	for i, h := range normalized {
		if h.StartLine < 1 || h.EndLine < h.StartLine || h.StartLine > len(lines) || h.EndLine > len(lines) {
			return nil, fmt.Errorf("hunk range %d-%d for %q is outside the %d-line primary snapshot", h.StartLine, h.EndLine, path, len(lines))
		}
		if i > 0 && h.StartLine <= normalized[i-1].EndLine {
			return nil, fmt.Errorf("hunk range %d-%d for %q overlaps %d-%d", h.StartLine, h.EndLine, path, normalized[i-1].StartLine, normalized[i-1].EndLine)
		}
	}
	for i := len(normalized) - 1; i >= 0; i-- {
		h := normalized[i]
		start := h.StartLine - 1
		end := h.EndLine
		replacement := splitMergeLines(h.Content)
		out := make([]string, 0, len(lines)-(end-start)+len(replacement))
		out = append(out, lines[:start]...)
		out = append(out, replacement...)
		out = append(out, lines[end:]...)
		lines = out
	}
	return textfile.EncodeBounded(joinMergeLines(lines), doc.Encoding(), resolvedTextLimits(data))
}

func promoteMutationPaths(plans []promoteMutation) []string {
	paths := make([]string, 0, len(plans))
	for _, plan := range plans {
		paths = append(paths, plan.path)
	}
	return paths
}

func promoteMutationIdentities(plans []promoteMutation) []tools.PrimaryMutation {
	identities := make([]tools.PrimaryMutation, 0, len(plans))
	for _, plan := range plans {
		identities = append(identities, tools.PrimaryMutation{RootID: plan.rootID, RelPath: plan.path})
	}
	return identities
}

func applyOriginalPromoteMutation(promote PromoteRoots, task *api.WorkerTask, plan promoteMutation, verify func(fseffect.Target) error) error {
	if !plan.originalExists {
		return promote.dropPrimary(task, plan.path, verify)
	}
	return promote.writePrimaryBytes(task, plan.path, plan.original, &plan.originalMode, verify)
}
