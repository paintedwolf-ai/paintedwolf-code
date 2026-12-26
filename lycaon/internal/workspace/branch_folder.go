package workspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// branchBase holds worker-branches on the state disk or on one identified volume.
type branchBase struct {
	root   *os.Root
	id     string
	owners map[string]string
}

func (base branchBase) owns(projectKey, jobID string) bool {
	return base.id == "" || base.owners[workerplacement.BranchKey(projectKey, jobID)] == base.id
}

func visitBranchBases(volumes *workerplacement.Volumes, branchRoot string, visit func(branchBase) error) error {
	var errs []error
	state, err := os.OpenRoot(fspath.DirectoryRootPath(branchRoot))
	if err == nil {
		errs = append(errs, visit(branchBase{root: state}))
		_ = state.Close()
	} else if !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	for id, root := range volumes.Roots {
		errs = append(errs, visit(branchBase{root: root, id: id, owners: volumes.Branches}))
	}
	return errors.Join(errs...)
}

// openBranchProject holds the directory containing this job, its locks,
// and its metadata. Only a lease may create the missing parent.
func openBranchProject(stateRoot, root string, create bool) (*os.Root, error) {
	parent := filepath.Dir(root)
	if enginepaths.WorkerPlacementFolderOf(root) == "" {
		if create {
			if err := os.MkdirAll(parent, 0o700); err != nil {
				return nil, err
			}
		}
		return os.OpenRoot(fspath.DirectoryRootPath(parent))
	}
	folder, found, err := workerplacement.BranchFolder(stateRoot, root)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrBranchVolumeUnavailable, root)
	}
	volume, err := workerplacement.OpenFolder(folder)
	if err != nil {
		// A missing volume must not be mistaken for an absent project.
		return nil, fmt.Errorf("%w: %s: %s", ErrBranchVolumeUnavailable, root, err.Error())
	}
	defer func() { _ = volume.Close() }()
	base, err := workerplacement.OpenDirectory(volume, enginepaths.WorkerBranchesDirName)
	if err != nil {
		return nil, err
	}
	defer func() { _ = base.Close() }()
	key := filepath.Base(parent)
	if create {
		if err := base.Mkdir(key, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	return workerplacement.OpenDirectory(base, key)
}

// Kernel mount queries and settlement use absolute names. If that name
// stopped identifying the held directory, keep the worker and its record.
func checkProject(project *os.Root) error {
	held, err := project.Stat(".")
	current, statErr := os.Lstat(filepath.Clean(project.Name()))
	if err != nil || statErr != nil || !current.IsDir() || !os.SameFile(held, current) {
		return fmt.Errorf("%w: %s", ErrBranchVolumeUnavailable, project.Name())
	}
	return nil
}

func openBranchLock(project *os.Root, name string) (*os.File, error) {
	if err := checkProject(project); err != nil {
		return nil, err
	}
	info, err := project.Lstat(name)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return project.OpenFile(name, os.O_CREATE|os.O_RDWR, 0o600)
	case err != nil:
		return nil, err
	case !info.Mode().IsRegular():
		return nil, os.ErrInvalid
	}
	return project.OpenFile(name, os.O_RDWR, 0o600)
}

// A waiter can acquire an unlinked lock after a failed preparation.
// Only the inode that another caller would open can serialize this job.
func checkHeldLock(project *os.Root, file *os.File) error {
	if err := checkProject(project); err != nil {
		return err
	}
	held, err := file.Stat()
	current, statErr := project.Lstat(filepath.Base(file.Name()))
	if err != nil || statErr != nil || !current.Mode().IsRegular() || !os.SameFile(held, current) {
		return errors.Join(ErrBranchInUse, err, statErr)
	}
	return nil
}

func removeHeldLocks(project *os.Root, jobID string) {
	_ = removeBranchLock(project, jobID+branchUseLockSuffix)
	_ = removeBranchLock(project, jobID+provisionLockSuffix)
}

func removeBranchLock(project *os.Root, name string) error {
	for _, suffix := range []string{branchUseLockSuffix, provisionLockSuffix} {
		if job, ok := strings.CutSuffix(name, suffix); ok && validBranchName(job) {
			if err := checkProject(project); err != nil {
				return err
			}
			if err := project.Remove(name); !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return nil
		}
	}
	return os.ErrInvalid
}

func openBranchMeta(stateRoot, root string) (*os.Root, error) {
	project, err := openBranchProject(stateRoot, root, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = project.Close() }()
	return workerplacement.OpenDirectory(project, filepath.Base(root)+enginepaths.JobMetaDirSuffix)
}

// ReadBranchMeta reads a worker record through its registered project directory.
func ReadBranchMeta(stateRoot, root string) (JobMeta, error) {
	dir, err := openBranchMeta(stateRoot, root)
	if err != nil {
		return JobMeta{}, err
	}
	defer func() { _ = dir.Close() }()
	return loadHeldMeta(dir)
}

func readProjectMeta(project *os.Root, jobID string) (JobMeta, error) {
	dir, err := workerplacement.OpenDirectory(project, jobID+enginepaths.JobMetaDirSuffix)
	if err != nil {
		return JobMeta{}, err
	}
	defer func() { _ = dir.Close() }()
	return loadHeldMeta(dir)
}

type projectDirectory struct {
	name        string
	unavailable bool
}

// Keep an unanswered job in discovery so startup can read its sibling
// metadata. Its name alone never establishes a usable tree.
func projectDirectories(project *os.Root) ([]projectDirectory, error) {
	names, err := workerplacement.DirectoryNames(project)
	if err != nil {
		return nil, err
	}
	return classifyProjectEntries(names, func(name string) (os.FileInfo, error) {
		return adapter.BoundedLstatIn(project, name)
	}), nil
}

func classifyProjectEntries(names []string, stat func(string) (os.FileInfo, error)) []projectDirectory {
	var dirs []projectDirectory
	for _, name := range names {
		if !validBranchName(strings.TrimSuffix(name, enginepaths.JobMetaDirSuffix)) {
			continue
		}
		info, err := stat(name)
		switch {
		case adapter.MountUnanswered(err):
			dirs = append(dirs, projectDirectory{name: name, unavailable: true})
		case err != nil:
			continue
		case info.IsDir():
			dirs = append(dirs, projectDirectory{name: name})
		}
	}
	return dirs
}
