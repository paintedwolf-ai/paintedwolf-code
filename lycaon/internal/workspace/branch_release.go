package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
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

var errPublishedCopy = fmt.Errorf("%w: published working copy", ErrBranchRetained)

// A publication describes captured changes, never the entire physical copy.
// Disconnected mounts instead require a separate working storage proof.
func (meta JobMeta) permitsCopyRemoval(evidence BranchEvidence) bool {
	return disconnectedMount(meta) ||
		meta.LastPublishedCheckpointID == "" && evidence.Checkpoint == nil && !evidence.Storage.HasPublication()
}

// The caller owns the folder exclusively and has settled any view.
// Only an unfinished preparation has never been exposed to a worker.
func removeReleasedTree(ctx context.Context, stateRoot string, project *os.Root, root string, mgr *Manager, storage *recovery.WorkingProof, retainedInRecovery bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	meta, readErr := readProjectMeta(project, BranchName(root))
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
		if errors.Is(readErr, os.ErrNotExist) {
			return nil
		}
		return removeVerifiedTree(stateRoot, project, verifiedTree{root: root}, storage, false)
	} else if err != nil {
		return err
	}
	evidence := BranchEvidence{StateRoot: stateRoot, Storage: storage}
	identity, err := fspath.EntryIdentity(root)
	if err != nil {
		return err
	}
	tree := verifiedTree{root: root, identity: identity}
	if err := tree.validate(); err != nil {
		return err
	}
	state := meta.folderState()
	samePreparation := state == folderSettled && fspath.SameEntryAcrossRestart(meta.Preparing, identity)
	if state == folderCleared || state == folderSettled && meta.Preparing != "" && !samePreparation {
		// Rebuilding creates the directory before recording its identity.
		// Only a non-recursive removal can take back this interruption.
		if err := removeEmptySkeleton(stateRoot, project, tree, storage, nil); err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
		return nil
	}
	if !meta.permitsCopyRemoval(evidence) {
		return errPublishedCopy
	}
	if samePreparation || retainedInRecovery {
		return removeVerifiedTree(stateRoot, project, tree, storage, false)
	}
	repos, err := repositoryEvidence(ctx, stateRoot, root, nil, nil, false)
	if err != nil {
		return err
	}
	digest, empty, err := workspacebaseline.ReleasedDigest(ctx, root, repos)
	if err != nil {
		return err
	}
	if empty && readErr != nil {
		return removeEmptySkeleton(stateRoot, project, tree, storage, nil)
	}
	if readErr != nil {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, readErr)
	}
	if p := meta.Release; p != nil {
		if !fspath.SameEntryAcrossRestart(p.Identity, identity) || p.Digest != digest {
			return ErrBranchRetained
		}
		return removeVerifiedTree(stateRoot, project, tree, storage, false)
	}
	if mgr != nil && meta.LastPublishedCheckpointID != "" {
		coord, journal, err := mgr.recoveryCoordinatorForJob(BranchName(root)) //nolint:contextcheck // The coordinator is shared across jobs.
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
	if evidence.StateRoot == "" {
		return fmt.Errorf("%w: worker folder %s: worker inspection requires the installation state folder", ErrBranchRetained, root)
	}
	checked, err := accountBranchFiles(ctx, root, ReleaseSavedBranch, evidence)
	if err != nil {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, err)
	}
	return removeVerifiedTree(stateRoot, project, checked.verified, storage, false)
}
