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
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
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
	// notFile means that a side is a folder or a link, which only a checkpoint can land.
	notFile bool
}

func preparePromoteResolutions(task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, paths []string, byPath map[string]api.WorkerPromoteResolution) ([]promoteMutation, error) {
	if task == nil {
		return nil, nil
	}
	promote := PromoteRootsForTask(task, roots)
	plans := make([]promoteMutation, 0, len(paths))
	for _, path := range paths {
		res, ok := byPath[path]
		if !ok {
			return nil, fmt.Errorf("promote resolution missing for %q", path)
		}
		plan, mutates, err := preparePromoteResolution(promote, task, roots, checkpointID, res)
		if err != nil {
			return nil, err
		}
		if mutates {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func preparePromoteResolution(promote PromoteRoots, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, res api.WorkerPromoteResolution) (promoteMutation, bool, error) {
	path := strings.TrimSpace(res.Path)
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
	var theirs workerSide
	if action == api.WorkerPromoteResolutionActionKeepTheirs {
		if theirs, err = readWorkerSide(task, roots, checkpointID, path, identity.Branch); err != nil {
			return promoteMutation{}, false, err
		}
		if theirs.notFile || notFile(identity.Primary) {
			return promoteMutation{path: path, rootID: identity.RootID, notFile: true}, true, nil
		}
	}
	if info, err := os.Stat(identity.Primary); err == nil && info.IsDir() {
		return promoteMutation{}, false, fmt.Errorf("the project has a folder at %q, which merged content cannot replace; choose keep_theirs, keep_ours, or drop", path)
	}
	original, originalExists, originalMode, err := readOptionalPromoteFile(identity.Primary)
	if err != nil {
		return promoteMutation{}, false, err
	}
	plan := promoteMutation{
		path: path, rootID: identity.RootID, original: original, originalExists: originalExists, originalMode: originalMode, targetExists: true,
	}
	switch action {
	case api.WorkerPromoteResolutionActionKeepTheirs:
		plan.target, plan.targetExists = theirs.body, theirs.exists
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

func notFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.Mode().IsRegular()
}

// workerSide is what a result has at a changed path. Nothing exists there when the worker deleted it.
type workerSide struct {
	body    []byte
	exists  bool
	notFile bool
}

// readWorkerSide reads the worker's side of a changed path from the result's checkpoint, or from its
// workspace when the result has none.
func readWorkerSide(task *api.WorkerTask, roots []projectroot.RootRef, checkpointID, relPath, branchPath string) (workerSide, error) {
	store, manifest, sealed, err := session.OpenTaskCheckpointStore(task, checkpointID)
	if err != nil {
		return workerSide{}, err
	}
	if sealed {
		return readSealedSide(store, manifest, roots, strings.TrimSpace(relPath))
	}
	if notFile(branchPath) {
		return workerSide{exists: true, notFile: true}, nil
	}
	if _, err := os.Lstat(branchPath); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return workerSide{}, nil
	}
	body, err := readPromoteFile(branchPath)
	return workerSide{body: body, exists: true}, err
}

// readSealedSide finds a path in a checkpoint chain, newest first.
func readSealedSide(store *checkpoint.Store, manifest checkpoint.Manifest, roots []projectroot.RootRef, want string) (workerSide, error) {
	seen := map[string]bool{}
	queue := []string{manifest.CheckpointID}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		m := manifest
		if id != manifest.CheckpointID {
			loaded, err := store.LoadManifest(id)
			if err != nil {
				return workerSide{}, err
			}
			m = loaded
		}
		for _, entry := range m.Entries {
			if session.QualifyCheckpointPath(entry.Path, roots) != want {
				continue
			}
			if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
				return workerSide{}, nil
			}
			if entry.Kind != layeredfs.EntryRegular {
				return workerSide{exists: true, notFile: true}, nil
			}
			body, err := store.ReadBlob(entry.Final.SHA256)
			return workerSide{body: body, exists: true}, err
		}
		queue = append(queue, m.ParentCheckpoints...)
	}
	return workerSide{}, fmt.Errorf("checkpoint %s does not contain path %q: %w", manifest.CheckpointID, want, os.ErrNotExist)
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
