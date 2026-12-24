package worker

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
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
}

// versionsOf reads a file as a result was given it and as the result left it.
type versionsOf func(rel string) (base, left checkpoint.FileVersion, err error)

func preparePromoteResolutions(task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, paths []string, byPath map[string]api.WorkerPromoteResolution, versions versionsOf) ([]promoteMutation, error) {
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
		plan, mutates, err := preparePromoteResolution(promote, task, roots, checkpointID, res, versions)
		if err != nil {
			return nil, err
		}
		if mutates {
			plans = append(plans, plan)
		}
	}
	return plans, nil
}

func preparePromoteResolution(promote PromoteRoots, task *api.WorkerTask, roots []projectroot.RootRef, checkpointID string, res api.WorkerPromoteResolution, versions versionsOf) (promoteMutation, bool, error) {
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
	original, originalExists, originalMode, err := readOptionalPromoteFile(identity.Primary)
	if err != nil {
		return promoteMutation{}, false, err
	}
	plan := promoteMutation{
		path: path, rootID: identity.RootID, original: original, originalExists: originalExists, originalMode: originalMode, targetExists: true,
	}
	switch action {
	case api.WorkerPromoteResolutionActionKeepTheirs:
		if raw, ok, cpErr := readSealedCheckpointFile(task, roots, checkpointID, path); ok || cpErr != nil {
			plan.target, err = raw, cpErr
		} else {
			plan.target, err = readPromoteFile(identity.Branch)
		}
	case "", api.WorkerPromoteResolutionActionKeepBoth:
		plan.target, err = resolvedPrimaryBytes(original, originalExists, path, res, versions)
	default:
		err = fmt.Errorf("unknown promote resolution action %q for %q", action, path)
	}
	if err != nil {
		return promoteMutation{}, false, err
	}
	return plan, true, nil
}

// readSealedCheckpointFile reads a regular file's bytes from the task's immutable checkpoint
// chain (newest first) without touching the worker's live workspace.
func readSealedCheckpointFile(task *api.WorkerTask, roots []projectroot.RootRef, checkpointID, relPath string) ([]byte, bool, error) {
	store, manifest, ok, err := session.OpenTaskCheckpointStore(task, checkpointID)
	if err != nil || !ok {
		return nil, ok, err
	}
	want := strings.TrimSpace(relPath)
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
			loaded, lErr := store.LoadManifest(id)
			if lErr != nil {
				return nil, true, lErr
			}
			m = loaded
		}
		for _, entry := range m.Entries {
			if session.QualifyCheckpointPath(entry.Path, roots) != want {
				continue
			}
			if entry.Deleted || entry.Kind == layeredfs.EntryAbsent {
				return nil, true, os.ErrNotExist
			}
			if entry.Kind != layeredfs.EntryRegular {
				return nil, true, fmt.Errorf("checkpoint entry %q is not a regular file", want)
			}
			raw, rErr := store.ReadBlob(entry.Final.SHA256)
			return raw, true, rErr
		}
		queue = append(queue, m.ParentCheckpoints...)
	}
	return nil, true, fmt.Errorf("checkpoint %s does not contain path %q: %w", manifest.CheckpointID, want, os.ErrNotExist)
}

func resolvedPrimaryBytes(original []byte, originalExists bool, path string, res api.WorkerPromoteResolution, versions versionsOf) ([]byte, error) {
	if len(res.Hunks) > 0 {
		base, left, err := versions(path)
		if err != nil {
			return nil, fmt.Errorf("read the result's %q: %w", path, err)
		}
		return applyHunkResolutions(base, checkpoint.FileVersion{Exists: originalExists, Body: original}, left, path, res.Hunks)
	}
	if strings.TrimSpace(res.Content) == "" {
		return nil, fmt.Errorf("keep_both for %q needs merged content or hunks; choose keep_theirs, keep_ours, or drop for an overlapping edit", path)
	}
	encoding := textfile.UTF8
	if originalExists {
		doc, _, err := textfile.Open(original, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
		if err != nil {
			return nil, err
		}
		encoding = doc.Encoding()
	}
	return textfile.EncodeBounded(res.Content, encoding, textfile.LimitsForRaw(promoteConflictMaxFileBytes))
}

func applyHunkResolutions(base, project, left checkpoint.FileVersion, path string, hunks []api.WorkerPromoteHunkResolution) ([]byte, error) {
	replacements := make([]checkpoint.LineReplacement, len(hunks))
	for i, h := range hunks {
		replacements[i] = checkpoint.LineReplacement{StartLine: h.StartLine, EndLine: h.EndLine, Content: h.Content}
	}
	body, err := checkpoint.ResolveFile(base, project, left, replacements)
	if err != nil {
		return nil, fmt.Errorf("hunks for %q: %w", path, err)
	}
	return body, nil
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
	if info.Size() > promoteConflictMaxFileBytes {
		return nil, false, 0, fs.ErrPermission
	}
	raw, err := io.ReadAll(io.LimitReader(f, promoteConflictMaxFileBytes+1))
	if err != nil {
		return nil, false, 0, err
	}
	if len(raw) > promoteConflictMaxFileBytes {
		return nil, false, 0, fs.ErrPermission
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
