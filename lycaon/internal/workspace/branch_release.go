package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// A release survives a stop between dropping the last reference and
// removing the folder. It cannot authorize dropping a reference.
type folderRelease struct {
	Identity string `json:"identity"`
	Digest   string `json:"digest"`
	Evicted  bool   `json:"evicted,omitempty"`
}

type verifiedTree struct{ root, identity string }

func (tree verifiedTree) validate() error {
	info, err := os.Lstat(tree.root)
	if err != nil {
		return err
	}
	id, err := fspath.EntryIdentity(tree.root)
	if err != nil {
		return err
	}
	if !info.IsDir() || !fspath.SameEntryAcrossRestart(tree.identity, id) {
		return fmt.Errorf("%w: replaced worker folder %s", ErrBranchRetained, tree.root)
	}
	return RefuseMountedBranch(tree.root)
}

func removeVerifiedTree(tree verifiedTree, storage *recovery.WorkingProof) error {
	if err := tree.validate(); err != nil {
		return err
	}
	meta := enginepaths.MetaDirForBranchRoot(tree.root)
	if _, err := os.Lstat(meta); errors.Is(err, os.ErrNotExist) {
		// An unrecorded empty folder needs only a nonrecursive removal.
		if storage != nil && storage.BackingDir() != "" {
			return ErrBranchRetained
		}
		return os.Remove(tree.root)
	} else if err != nil {
		return err
	}
	target := filepath.Join(filepath.Base(meta), enginepaths.WorkerRemoving.Name(), "tree")
	defer fseffect.ReleaseCachedParents(filepath.Dir(tree.root))
	if err := fseffect.RenameGuarded(filepath.Dir(tree.root), filepath.Base(tree.root), target, tree.identity); err != nil {
		return err
	}
	return finishTreeRemoval(tree.root, storage)
}

func finishTreeRemoval(root string, storage *recovery.WorkingProof) error {
	if storage != nil {
		if err := storage.MoveToRemoving(); err != nil {
			return err
		}
	}
	path := filepath.Join(enginepaths.MetaDirForBranchRoot(root), enginepaths.WorkerRemoving.Name())
	dir, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !dir.IsDir() {
		return errors.Join(ErrBranchRetained, err)
	}
	tree := filepath.Join(path, "tree")
	info, err := os.Lstat(tree)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.IsDir() {
		return errors.Join(ErrBranchRetained, err)
	}
	if err := RefuseMountedBranch(tree); err != nil {
		return err
	}
	return adapter.RemoveAllForceWritable(tree)
}

var errPublishedCopy = fmt.Errorf("%w: published working copy", ErrBranchRetained)

// A publication describes captured changes, never the entire physical copy.
// Disconnected mounts instead require a separate working storage proof.
func (meta JobMeta) permitsCopyRemoval(evidence BranchEvidence) bool {
	return disconnectedMount(meta) ||
		meta.LastPublishedCheckpointID == "" && evidence.Checkpoint == nil && !evidence.Storage.HasPublication()
}

// The caller owns the folder exclusively and has settled any view.
// Only an unfinished preparation has never been exposed to a worker.
func removeReleasedTree(ctx context.Context, root string, owner *Manager, storage *recovery.WorkingProof) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	meta, readErr := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, readErr)
	}
	if readErr == nil {
		if disconnectedMount(meta) {
			if err := verifyMountStorage(root, meta, storage); err != nil {
				return err
			}
		}
		switch meta.folderState() {
		case folderCleared, folderMaterialized, folderSettled:
		case folderUnknown, folderUnfinished, folderMounted:
			return ErrBranchRetained
		}
	}
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return finishTreeRemoval(root, storage)
	} else if err != nil {
		return err
	}
	evidence := BranchEvidence{Storage: storage}
	if !meta.permitsCopyRemoval(evidence) {
		return errPublishedCopy
	}
	identity, err := fspath.EntryIdentity(root)
	if err != nil {
		return err
	}
	tree := verifiedTree{root: root, identity: identity}
	if err := tree.validate(); err != nil {
		return err
	}
	if readErr == nil {
		state := meta.folderState()
		if state == folderCleared {
			return fmt.Errorf("%w: worker folder %s appeared after eviction", ErrBranchRetained, root)
		}
		if state == folderSettled && fspath.SameEntryAcrossRestart(meta.Preparing, identity) {
			return removeVerifiedTree(tree, storage)
		}
	}
	repos, err := repositoryEvidence(ctx, root, nil, nil, false)
	if err != nil {
		return err
	}
	digest, empty, err := workspacebaseline.ReleasedDigest(ctx, root, repos)
	if err != nil {
		return err
	}
	if empty && readErr != nil {
		if storage != nil && storage.BackingDir() != "" {
			return ErrBranchRetained
		}
		if err := tree.validate(); err != nil {
			return err
		}
		return os.Remove(root)
	}
	if readErr != nil {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, readErr)
	}
	if p := meta.Release; p != nil {
		if !fspath.SameEntryAcrossRestart(p.Identity, identity) || p.Digest != digest {
			return ErrBranchRetained
		}
		return removeVerifiedTree(tree, storage)
	}
	if owner != nil && meta.LastPublishedCheckpointID != "" {
		coord, journal, err := owner.recoveryCoordinatorForJob(jobIDForBranch(root)) //nolint:contextcheck // The coordinator is shared across jobs.
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBranchRetained, err)
		}
		if journal.LastPublishedCheckpointID != meta.LastPublishedCheckpointID || journal.ActivePhase != "" {
			return ErrBranchRetained
		}
		m, err := coord.VerifyCheckpointReconstructible(ctx, meta.LastPublishedCheckpointID)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrBranchRetained, err)
		}
		evidence.Checkpoint = &m
	}
	checked, err := InspectBranch(ctx, root, ReleaseSavedBranch, evidence)
	if err != nil {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, err)
	}
	return removeVerifiedTree(checked.verified, storage)
}
