package worker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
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
	mkdir          os.FileMode
	// notFile means that a side is a folder or a link, which only a checkpoint can land.
	notFile bool
}

func preparePromoteResolutions(work promoteWork, assessment *PromoteAssessment, paths []string, byPath map[string]api.WorkerPromoteResolution) ([]promoteMutation, error) {
	promote := PromoteRootsForTask(work.task, work.roots)
	plans := make([]promoteMutation, 0, len(paths))
	for _, path := range paths {
		res, ok := byPath[path]
		if !ok {
			return nil, fmt.Errorf("promote resolution missing for %q", path)
		}
		plan, mutates, err := preparePromoteResolution(promote, work, assessment, res)
		if err != nil {
			return nil, err
		}
		if mutates {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func preparePromoteResolution(promote PromoteRoots, work promoteWork, assessment *PromoteAssessment, res api.WorkerPromoteResolution) (promoteMutation, bool, error) {
	path := strings.TrimSpace(res.Path)
	if path == "" {
		return promoteMutation{}, false, nil
	}
	action := api.WorkerPromoteResolutionAction(strings.TrimSpace(string(res.Action)))
	identity, err := promote.locateIdentity(work.task, path)
	if err != nil {
		return promoteMutation{}, false, err
	}
	originalEntry, ok := assessment.primary[path]
	if !ok {
		originalEntry = assessment.projectEntry(promote, work.task, identity)
		assessment.primary[path] = originalEntry
	}
	if originalEntry.unread {
		return promoteMutation{}, false, fmt.Errorf("cannot read project entry %q", path)
	}
	var target []byte
	var exists, special bool
	if work.inspection.CheckpointID == "" {
		body, version, err := readPromotionInput(promote, identity)
		if err != nil {
			return promoteMutation{}, false, err
		}
		if prior, ok := assessment.worker[path]; ok && prior != version {
			return promoteMutation{}, false, fmt.Errorf("worker changed while resolving %q", path)
		}
		assessment.worker[path] = version
		if action == api.WorkerPromoteResolutionActionKeepTheirs && version.mode.IsDir() {
			verdict := assessLiveFolder(originalEntry, path, version.mode)
			if verdict.isConflict {
				return promoteMutation{}, false, fmt.Errorf("cannot create worker folder at %q", path)
			}
			return promoteMutation{path: path, rootID: identity.RootID, mkdir: version.mode}, !verdict.noop, nil
		}
		target, exists, special = body, version.exists, version.exists && !version.mode.IsRegular()
	} else if action == api.WorkerPromoteResolutionActionKeepTheirs {
		body, kind, err := work.inspection.SealedFile(path)
		if err != nil {
			return promoteMutation{}, false, err
		}
		target, exists, special = body, kind != layeredfs.EntryAbsent, kind != layeredfs.EntryRegular && kind != layeredfs.EntryAbsent
	}
	if action == api.WorkerPromoteResolutionActionDrop || action == api.WorkerPromoteResolutionActionKeepOurs {
		return promoteMutation{}, false, nil
	}
	if action == api.WorkerPromoteResolutionActionKeepTheirs && (originalEntry.exists && !originalEntry.mode.IsRegular() || special) {
		return promoteMutation{path: path, rootID: identity.RootID, notFile: true}, true, nil
	}
	if originalEntry.mode&os.ModeSymlink != 0 && work.inspection.CheckpointID != "" {
		// A manual replacement uses the supplied bytes, never the link destination.
		originalEntry = promotePrimarySnapshot{}
	}
	if originalEntry.exists && !originalEntry.mode.IsRegular() {
		return promoteMutation{}, false, fmt.Errorf("merged content cannot replace project entry %q", path)
	}
	original, originalExists, originalMode := originalEntry.content, originalEntry.exists, originalEntry.mode

	plan := promoteMutation{
		path: path, rootID: identity.RootID, original: original, originalExists: originalExists, originalMode: originalMode, targetExists: true,
	}
	switch action {
	case api.WorkerPromoteResolutionActionKeepTheirs:
		plan.target, plan.targetExists = target, exists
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

func readOptionalPromoteFile(path string) ([]byte, bool, os.FileMode, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) || errors.Is(err, syscall.ENOTDIR) {
			return nil, false, 0, nil
		}
		return nil, false, 0, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, false, 0, err
	}
	if info.IsDir() {
		return nil, false, 0, os.ErrNotExist
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		return nil, false, 0, err
	}
	return raw, true, info.Mode().Perm(), nil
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
