package workerplacement

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// Rollback gives up only the branch this preparation added.
func (d Decision) Rollback(ctx context.Context, stateRoot string) error {
	if d.reservedBranch == "" {
		return nil
	}
	return forget(context.WithoutCancel(ctx), stateRoot, d.reservedBranch, d.Folder.ID)
}

// ForgetBranch releases the worker's share of its volume folder.
func ForgetBranch(ctx context.Context, stateRoot, projectKey, jobID string) error {
	return forget(ctx, stateRoot, BranchKey(projectKey, jobID), "")
}

func (r Registry) inUse(id string) bool {
	for _, owner := range r.Branches {
		if owner == id {
			return true
		}
	}
	return false
}

func forget(ctx context.Context, stateRoot, key, expected string) error {
	return mutate(ctx, stateRoot, func(r *Registry) error {
		id, ok := r.Branches[key]
		if !ok || expected != "" && expected != id {
			return nil
		}
		folder, found := r.folder(id)
		if !found {
			return fmt.Errorf("missing placement folder %s for %s", id, key)
		}
		delete(r.Branches, key)
		// Persist the last departure first. If removal or the final save
		// fails, the folder remains registered without a phantom user.
		if err := save(stateRoot, *r); err != nil {
			return err
		}
		if r.inUse(id) {
			return nil
		}
		if err := removeUnusedFolder(folder); err != nil {
			return err
		}
		return r.dropFolder(stateRoot, id)
	})
}

func (r *Registry) dropFolder(stateRoot, id string) error {
	r.Folders = slices.DeleteFunc(r.Folders, func(f Folder) bool { return f.ID == id })
	for key, owner := range r.Branches {
		if owner == id {
			delete(r.Branches, key)
		}
	}
	return save(stateRoot, *r)
}

// A lost branch row cannot authorize deletion of the tree it used to name.
// Remove directories individually, so a new file also stops cleanup.
func removeUnusedFolder(folder Folder) error {
	if !enginepaths.IsWorkerPlacementDirName(filepath.Base(folder.Path)) {
		return fmt.Errorf("refusing to remove unavailable placement folder %s", folder.Path)
	}
	root, err := OpenFolder(folder)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	names, err := DirectoryNames(root)
	if err != nil {
		return err
	}
	var files []string
	hasBranches := false
	for _, name := range names {
		switch name {
		case markerFileName:
			continue
		case enginepaths.WorkerBranchesDirName:
			hasBranches = true
		default:
			if err := verifyExclusion(root, name); err != nil {
				return err
			}
			files = append(files, name)
		}
	}
	if hasBranches {
		branches, err := fspath.OpenDirectory(root, enginepaths.WorkerBranchesDirName, nil)
		if err != nil {
			return err
		}
		defer func() { _ = branches.Close() }()
		projects, err := DirectoryNames(branches)
		if err != nil {
			return err
		}
		for _, name := range projects {
			project, err := fspath.OpenDirectory(branches, name, nil)
			if err != nil {
				return err
			}
			entries, err := DirectoryNames(project)
			_ = project.Close()
			if err != nil {
				return err
			}
			if len(entries) != 0 {
				return fmt.Errorf("unexpected contents in placement project: %s", name)
			}
		}
		for _, name := range projects {
			if err := branches.Remove(name); err != nil {
				return err
			}
		}
		if err := root.Remove(enginepaths.WorkerBranchesDirName); err != nil {
			return err
		}
	}
	for _, name := range files {
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	if err := root.Remove(markerFileName); err != nil {
		return err
	}
	return removeEmptyFolder(root)
}

func verifyExclusion(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return err
	}
	if info.Mode().IsRegular() {
		target := fseffect.StagingTarget(name)
		if _, exclusion := exclusionFiles()[target]; exclusion || target == markerFileName {
			return nil
		}
		if want, known := exclusionFiles()[name]; known && info.Size() == int64(len(want)) {
			body, err := ReadPrivateFile(root, name)
			if err == nil && string(body) == want {
				return nil
			}
		}
	}
	return fmt.Errorf("unexpected file in placement folder: %s", filepath.Join(root.Name(), name))
}

// A stop between mkdir and the first marker rename can leave only the
// marker's staging file. Inspect everything before removing anything.
func removeFirstWrite(path string) error {
	root, err := openPrivateFolder(path, os.Geteuid())
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := DirectoryNames(root)
	if err != nil {
		return err
	}
	for _, name := range entries {
		info, err := root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || fseffect.StagingTarget(name) != markerFileName {
			return fmt.Errorf("%w: unexpected contents in %s", ErrFolderUnrecognized, path)
		}
	}
	for _, name := range entries {
		if err := root.Remove(name); err != nil {
			return err
		}
	}
	return removeEmptyFolder(root)
}

func removeEmptyFolder(root *os.Root) error {
	path := filepath.Clean(root.Name())
	held, err := root.Stat(".")
	current, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !current.IsDir() || !os.SameFile(held, current) {
		return ErrFolderNotPrivate
	}
	if err := syscall.Rmdir(path); err != nil {
		return fmt.Errorf("remove empty placement directory %s: %w", path, err)
	}
	return nil
}

// PurgeReport says what a purge removed and what it could not reach.
type PurgeReport struct {
	Removed     []string
	Unavailable []string
}

// Purge removes every reachable folder and its records. A folder on an absent
// volume stays recorded, so a later purge can still find it.
func Purge(ctx context.Context, stateRoot string) (PurgeReport, error) {
	var report PurgeReport
	err := mutate(ctx, stateRoot, func(r *Registry) error {
		var errs []error
		for _, folder := range slices.Clone(r.Folders) {
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, err)...)
			}
			if !enginepaths.IsWorkerPlacementDirName(filepath.Base(folder.Path)) {
				report.Unavailable = append(report.Unavailable, folder.Path)
				continue
			}
			root, err := OpenFolder(folder)
			if err != nil {
				report.Unavailable = append(report.Unavailable, folder.Path)
				continue
			}
			err = purgeContents(root)
			_ = root.Close()
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if err := r.dropFolder(stateRoot, folder.ID); err != nil {
				return errors.Join(append(errs, err)...)
			}
			report.Removed = append(report.Removed, folder.Path)
		}
		return errors.Join(errs...)
	})
	return report, err
}

func purgeContents(root *os.Root) error {
	entries, err := DirectoryNames(root)
	if err != nil {
		return err
	}
	for _, name := range entries {
		if name != markerFileName {
			if err := root.RemoveAll(name); err != nil {
				return err
			}
		}
	}
	if err := root.Remove(markerFileName); err != nil {
		return err
	}
	return removeEmptyFolder(root)
}
