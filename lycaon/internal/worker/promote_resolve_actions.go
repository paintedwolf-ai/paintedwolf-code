package worker

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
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

// versionsOf reads a file as a result was given it and as the result left it.
// When needBase is false, only the worker's version is read.
type versionsOf func(path string, needBase bool) (base, left checkpoint.FileVersion, err error)

func preparePromoteResolutions(task *api.WorkerTask, roots []projectroot.RootRef, paths []string, byPath map[string]api.WorkerPromoteResolution, versions versionsOf) ([]promoteMutation, error) {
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
		plan, mutates, err := preparePromoteResolution(promote, task, res, versions)
		if err != nil {
			return nil, err
		}
		if mutates {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func preparePromoteResolution(promote PromoteRoots, task *api.WorkerTask, res api.WorkerPromoteResolution, versions versionsOf) (promoteMutation, bool, error) {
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
	if action == api.WorkerPromoteResolutionActionKeepTheirs && (notFile(identity.Primary) || notFile(identity.Branch)) {
		return promoteMutation{path: path, rootID: identity.RootID, notFile: true}, true, nil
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
		plan.target, plan.targetExists, err = readWorkerFile(identity.Branch)
	case "", api.WorkerPromoteResolutionActionKeepBoth:
		plan.target, err = resolvedPrimaryBytes(checkpoint.FileVersion{Exists: originalExists, Body: original}, path, res, versions)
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

// readWorkerFile reads the worker's side of a changed path, which is absent when the worker
// deleted it.
func readWorkerFile(path string) ([]byte, bool, error) {
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil, false, nil
	}
	body, err := readPromoteFile(path)
	return body, true, err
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

func resolvedPrimaryBytes(project checkpoint.FileVersion, path string, res api.WorkerPromoteResolution, versions versionsOf) ([]byte, error) {
	if len(res.Hunks) > 0 {
		base, left, err := versions(path, true)
		if err != nil {
			return nil, fmt.Errorf("read the result's %q: %w", path, err)
		}
		replacements := make([]checkpoint.LineReplacement, len(res.Hunks))
		for i, h := range res.Hunks {
			replacements[i] = checkpoint.LineReplacement{StartLine: h.StartLine, EndLine: h.EndLine, Content: h.Content}
		}
		body, err := checkpoint.ResolveFile(base, project, left, replacements)
		if err != nil {
			return nil, fmt.Errorf("hunks for %q: %w", path, err)
		}
		return body, nil
	}
	if strings.TrimSpace(res.Content) == "" {
		return nil, fmt.Errorf("keep_both for %q needs merged content or hunks; choose keep_theirs, keep_ours, or drop for an overlapping edit", path)
	}
	stored := project
	if !project.Exists {
		// The worker's file is the only one there is to follow.
		var err error
		if _, stored, err = versions(path, false); err != nil {
			return nil, fmt.Errorf("read the result's %q: %w", path, err)
		}
	}
	return encodeAsStored(stored.Body, res.Content)
}

// encodeAsStored writes a text in the encoding of a stored file. The lines that
// the file has too keep their endings.
func encodeAsStored(stored []byte, content string) ([]byte, error) {
	limits := textfile.LimitsForRaw(int64(len(stored)) + promoteConflictMaxFileBytes)
	text, detection, err := textfile.Decode(stored, limits)
	if err != nil {
		return nil, err
	}
	content, _, err = textfile.SerializePreservingMixedEOL(text, content, textfile.EOLOf(text))
	if err != nil {
		return nil, err
	}
	return textfile.EncodeBounded(content, detection.Encoding, limits)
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
