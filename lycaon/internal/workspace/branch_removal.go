package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// The caller holds exclusive use and provision. Only the change in what
// a backup can see needs the device lock. Reclaim the bytes afterwards.
func removeVerifiedTree(stateRoot string, project *os.Root, tree verifiedTree, storage *recovery.WorkingProof, evict bool) error {
	if err := checkProject(project); err != nil {
		return err
	}
	jobID := BranchName(tree.root)
	_, err := project.Lstat(jobID)
	if err == nil {
		if tree.identity == "" {
			return ErrBranchRetained
		}
		if err := tree.validate(); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if tree.identity != "" && !evict {
		return ErrBranchRetained
	}
	meta, err := workerplacement.OpenDirectory(project, jobID+enginepaths.JobMetaDirSuffix)
	if errors.Is(err, os.ErrNotExist) && !evict {
		return removeEmptySkeleton(stateRoot, project, tree, storage, nil)
	}
	if err != nil {
		return err
	}
	defer func() { _ = meta.Close() }()
	if err := stageWorkerRemoval(stateRoot, project, meta, tree, storage, evict); err != nil {
		return err
	}
	return finishTreeRemoval(meta)
}

// Before the first layout write there is no record to own a staged
// removal. Only an empty directory can be taken back in this state.
func removeEmptySkeleton(stateRoot string, project *os.Root, tree verifiedTree, storage *recovery.WorkingProof, firstRecord *os.Root) error {
	if storage != nil && storage.BackingDir() != "" {
		return ErrBranchRetained
	}
	if tree.identity == "" {
		return nil
	}
	if err := tree.validate(); err != nil {
		return err
	}
	lock := bloblifecycle.ForDevice(stateRoot)
	if !lock.TryLock() {
		return ErrBranchRetained
	}
	defer lock.Unlock()
	if err := checkProject(project); err != nil {
		return err
	}
	name := BranchName(tree.root)
	if firstRecord != nil {
		// A sync failure can follow a successful rename. Keep the tree
		// with its record for unbound recovery unless the folder is empty.
		if err := withdrawEmptyRecord(project, firstRecord, name); err != nil {
			return err
		}
	}
	return project.Remove(name)
}

func withdrawEmptyRecord(project, dir *os.Root, job string) error {
	if err := checkProject(project); err != nil {
		return err
	}
	name := job + enginepaths.JobMetaDirSuffix
	held, err := dir.Stat(".")
	current, statErr := project.Lstat(name)
	if err != nil || statErr != nil || !os.SameFile(held, current) {
		return errors.Join(ErrBranchRetained, err, statErr)
	}
	if err := project.Remove(name); err != nil {
		return errors.Join(ErrBranchRetained, err)
	}
	return nil
}

func stageWorkerRemoval(stateRoot string, project, dir *os.Root, tree verifiedTree, storage *recovery.WorkingProof, evict bool) error {
	lock := bloblifecycle.ForDevice(stateRoot)
	if !lock.TryLock() {
		return ErrBranchRetained
	}
	defer lock.Unlock()
	if err := checkProject(project); err != nil {
		return err
	}
	if err := checkProject(dir); err != nil {
		return err
	}
	var meta JobMeta
	if evict {
		var err error
		meta, err = loadHeldMeta(dir)
		if err != nil {
			return err
		}
		if meta.Release == nil || meta.Release.Identity != tree.identity {
			return ErrBranchRetained
		}
		if meta.folderState().finished() {
			meta.markSettled()
			if err := writeHeldMeta(dir, meta, replaceRecord); err != nil {
				return err
			}
		}
	}
	jobID := BranchName(tree.root)
	if _, err := project.Lstat(jobID); err == nil {
		if tree.identity == "" {
			return ErrBranchRetained
		}
		target := filepath.Join(jobID+enginepaths.JobMetaDirSuffix, enginepaths.WorkerRemoving.Name(), "tree")
		defer fseffect.ReleaseCachedParents(project.Name())
		if err := fseffect.RenameGuarded(project.Name(), jobID, target, tree.identity); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, part := range []enginepaths.WorkerMetadata{enginepaths.WorkerPristine, enginepaths.WorkerStatManifest} {
		info, err := dir.Lstat(part.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() != (part == enginepaths.WorkerPristine) || !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("%w: unexpected %s", ErrBranchRetained, part.Name())
		}
		id, err := fspath.EntryIdentity(filepath.Join(dir.Name(), part.Name()))
		if err != nil {
			return err
		}
		defer fseffect.ReleaseCachedParents(dir.Name())
		if err := fseffect.RenameGuarded(dir.Name(), part.Name(), filepath.Join(enginepaths.WorkerRemoving.Name(), part.Name()), id); err != nil {
			return err
		}
	}
	if storage != nil {
		if err := storage.MoveToRemoving(); err != nil {
			return err
		}
	}
	if evict {
		meta.Release.Evicted = true
		return writeHeldMeta(dir, meta, replaceRecord)
	}
	return nil
}

func finishTreeRemoval(meta *os.Root) error {
	removing, err := workerplacement.OpenDirectory(meta, enginepaths.WorkerRemoving.Name())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = removing.Close() }()
	for _, name := range []string{"tree", enginepaths.WorkerPristine.Name()} {
		info, err := removing.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil || !info.IsDir() {
			return errors.Join(ErrBranchRetained, err)
		}
		if err := refuseMountedProject(removing, name); err != nil {
			return err
		}
		if err := adapter.RemoveAllForceWritable(filepath.Join(removing.Name(), name)); err != nil {
			return err
		}
	}
	if err := removing.Remove(enginepaths.WorkerStatManifest.Name()); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
