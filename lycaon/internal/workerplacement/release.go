package workerplacement

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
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
	var dirs, files []string
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != "." {
				dirs = append(dirs, path)
			}
			return nil
		}
		if path == markerFileName {
			return nil
		}
		if entry.Type().IsRegular() && filepath.Base(path) == path {
			target := fseffect.StagingTarget(path)
			if _, exclusion := exclusionFiles()[target]; exclusion || target == markerFileName {
				files = append(files, path)
				return nil
			}
		}
		if want, known := exclusionFiles()[path]; known && entry.Type().IsRegular() {
			info, err := root.Lstat(path)
			if err != nil || info.Size() != int64(len(want)) {
				return fmt.Errorf("unexpected file in placement folder: %s", path)
			}
			body, err := ReadPrivateFile(root, path)
			if err == nil && string(body) == want {
				files = append(files, path)
				return nil
			}
		}
		return fmt.Errorf("unexpected file in placement folder: %s", filepath.Join(folder.Path, path))
	})
	if err != nil {
		return err
	}
	slices.Reverse(dirs)
	for _, path := range append(dirs, files...) {
		if err := root.Remove(path); err != nil {
			return err
		}
	}
	if err := root.Remove(markerFileName); err != nil {
		return err
	}
	return removeEmptyFolder(root)
}

// A stop between mkdir and the first marker rename can leave only the
// marker's staging file. Inspect everything before removing anything.
func removeFirstWrite(path string) error {
	root, err := openPrivateFolder(path, os.Geteuid())
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || fseffect.StagingTarget(entry.Name()) != markerFileName {
			return fmt.Errorf("unrecognized contents in %s: %w", path, fs.ErrPermission)
		}
	}
	for _, entry := range entries {
		if err := root.Remove(entry.Name()); err != nil {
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
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != markerFileName {
			if err := root.RemoveAll(entry.Name()); err != nil {
				return err
			}
		}
	}
	if err := root.Remove(markerFileName); err != nil {
		return err
	}
	return removeEmptyFolder(root)
}
