package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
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

func removeVerifiedTree(tree verifiedTree) error {
	if err := tree.validate(); err != nil {
		return err
	}
	return os.RemoveAll(tree.root)
}

func removeBranchMetadata(root string) error {
	dir := enginepaths.MetaDirForBranchRoot(root)
	// No record can authorize deleting the other contents of this directory.
	if info, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	} else if !info.IsDir() {
		return fmt.Errorf("%w: %s", ErrBranchRetained, dir)
	}
	if info, err := os.Lstat(jobMetaPath(dir)); errors.Is(err, os.ErrNotExist) {
		if err := os.Remove(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %w", ErrBranchRetained, err)
		}
		return nil
	} else if err != nil {
		return err
	} else if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrBranchRetained, jobMetaPath(dir))
	}
	return os.RemoveAll(dir)
}

// The caller owns the folder exclusively and has settled any view.
// Only an unfinished preparation has never been exposed to a worker.
func removeReleasedTree(ctx context.Context, root string, owner *Manager) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	meta, readErr := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, readErr)
	}
	if readErr == nil {
		switch meta.folderState() {
		case folderCleared, folderMaterialized, folderSettled:
		case folderUnknown, folderUnfinished, folderMounted:
			return ErrBranchRetained
		}
	}
	if _, err := os.Lstat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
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
			return removeVerifiedTree(tree)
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
	if empty {
		return removeVerifiedTree(tree)
	}
	if readErr != nil {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, readErr)
	}
	if p := meta.Release; p != nil && fspath.SameEntryAcrossRestart(p.Identity, identity) && p.Digest == digest {
		return removeVerifiedTree(tree)
	}
	// A direct teardown can still prove a published result through its
	// runtime. Sweeps without a receipt can rely only on project copies.
	var evidence BranchEvidence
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
	return removeVerifiedTree(checked.verified)
}
