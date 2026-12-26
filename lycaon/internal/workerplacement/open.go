package workerplacement

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
)

// OpenFolder binds a registered folder to its marker on the current disk.
// Keep the returned directory open for all reads and changes.
func OpenFolder(folder Folder) (*os.Root, error) {
	root, err := openPrivateFolder(folder.Path, os.Geteuid())
	if err != nil {
		return nil, err
	}
	m, err := markerIn(root)
	if err != nil || m.ID == "" || m.ID != folder.ID {
		_ = root.Close()
		return nil, fmt.Errorf("unavailable placement folder %s: %w", folder.Path, errors.Join(ErrFolderNotPrivate, err))
	}
	return root, nil
}

func openPrivateFolder(path string, uid int) (*os.Root, error) {
	root, err := os.OpenRoot(fspath.DirectoryRootPath(path))
	if err != nil {
		if _, statErr := os.Lstat(path); errors.Is(statErr, os.ErrNotExist) {
			return nil, statErr
		}
		return nil, errors.Join(ErrFolderNotPrivate, err)
	}
	held, err := root.Stat(".")
	current, statErr := os.Lstat(path)
	if err != nil || statErr != nil || !current.IsDir() || !os.SameFile(current, held) || !privateOwner(held, uid) {
		_ = root.Close()
		return nil, fmt.Errorf("%w: %s", ErrFolderNotPrivate, filepath.Base(path))
	}
	return root, nil
}

// OpenDirectory descends one real directory. A link to another project
// within the same placement must not authorize operations on that project.
func OpenDirectory(parent *os.Root, name string) (*os.Root, error) {
	if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name {
		return nil, os.ErrInvalid
	}
	child, err := parent.OpenRoot(fspath.DirectoryRootPath(name))
	if err != nil {
		return nil, err
	}
	held, err := child.Stat(".")
	current, statErr := parent.Lstat(name)
	if err != nil || statErr != nil || !current.IsDir() || !os.SameFile(current, held) {
		_ = child.Close()
		return nil, fmt.Errorf("directory changed: %s", name)
	}
	return child, nil
}

// ReadPrivateFile reads one regular record in a held directory. Only a
// missing entry counts as absence. A broken link or a replacement does not.
func ReadPrivateFile(folder *os.Root, name string) ([]byte, error) {
	if !filepath.IsLocal(name) || name == "." || filepath.Base(name) != name {
		return nil, os.ErrInvalid
	}
	entry, err := folder.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !entry.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s: %w", name, os.ErrInvalid)
	}
	handle, err := openPrivateFile(folder, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("record disappeared: %s: %w", name, os.ErrInvalid)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = handle.Close() }()
	info, err := handle.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(entry, info) {
		return nil, fmt.Errorf("record changed: %s: %w", name, os.ErrInvalid)
	}
	return io.ReadAll(handle)
}

// BranchFolder resolves only the registration, without probing a disk.
func BranchFolder(stateRoot, root string) (Folder, bool, error) {
	path := enginepaths.WorkerPlacementFolderOf(root)
	if path == "" || stateRoot == "" {
		return Folder{}, false, nil
	}
	registry, err := Load(stateRoot)
	if err != nil {
		return Folder{}, false, err
	}
	key := BranchKey(filepath.Base(filepath.Dir(root)), filepath.Base(root))
	id, found := registry.Branches[key]
	if !found {
		return Folder{}, false, nil
	}
	folder, ok := registry.folder(id)
	if !ok {
		return Folder{}, false, fmt.Errorf("%w: unregistered branch folder %q", ErrUnknownRegistryFormat, id)
	}
	return folder, folder.Path == path && filepath.Dir(filepath.Dir(root)) == folder.BranchesRoot(), nil
}

// Volumes holds the placement directories for one inventory or sweep.
// An absent disk still owns its rows, even when another disk uses its path.
type Volumes struct {
	Registry
	Roots map[string]*os.Root
}

func OpenVolumes(stateRoot string) (*Volumes, error) {
	registry, err := Load(stateRoot)
	if err != nil {
		return nil, err
	}
	v := &Volumes{Registry: registry, Roots: make(map[string]*os.Root)}
	for _, folder := range registry.Folders {
		root, err := OpenFolder(folder)
		if err != nil {
			continue
		}
		base, err := OpenDirectory(root, enginepaths.WorkerBranchesDirName)
		_ = root.Close()
		if err == nil {
			v.Roots[folder.ID] = base
		}
	}
	return v, nil
}

func (v *Volumes) Close() {
	for _, base := range v.Roots {
		_ = base.Close()
	}
}

// DirectoryNames avoids ReadDir's eager stat on every entry opened
// through os.Root. A job can still be a disconnected mount at startup.
func DirectoryNames(root *os.Root) ([]string, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	names, err := dir.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}
