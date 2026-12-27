package workerplacement

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

const markerFileName = "placement.json"

// marker lives in the folder, so it travels with a volume that moves.
type marker struct {
	FormatVersion int    `json:"format_version"`
	ID            string `json:"id"`
	StateKey      string `json:"state_key"`
}

func readMarker(folder string) (marker, error) {
	root, err := openPrivateFolder(folder, os.Geteuid())
	if err != nil {
		return marker{}, err
	}
	defer func() { _ = root.Close() }()
	return markerIn(root)
}

func markerIn(root *os.Root) (marker, error) {
	raw, err := ReadPrivateFile(root, markerFileName)
	if err != nil {
		return marker{}, err
	}
	var out marker
	if err := json.Unmarshal(raw, &out); err != nil {
		return marker{}, err
	}
	if out.FormatVersion != registryFormat {
		return marker{}, fmt.Errorf("%w: marker %d", ErrUnknownRegistryFormat, out.FormatVersion)
	}
	return out, nil
}

func writeMarker(root *os.Root, id, stateRoot string) error {
	raw, err := json.Marshal(marker{FormatVersion: registryFormat, ID: id, StateKey: enginepaths.ProjectKey(stateRoot)})
	if err != nil {
		return err
	}
	return writeFolderFile(root, markerFileName, raw)
}

func writeFolderFile(root *os.Root, name string, raw []byte) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	identity, err := fspath.FileIdentity(dir)
	if err != nil {
		return err
	}
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location:               fseffect.Location{Root: filepath.Clean(root.Name()), Rel: name},
		ExpectedParentIdentity: identity,
		Source:                 bytes.NewReader(raw),
		Mode:                   0o600,
	})
	return err
}

// BranchAvailable checks the disk at use time. Resolving a saved address
// must still work while its disk is away, even if another disk is there.
func BranchAvailable(stateRoot, root string) (bool, error) {
	if enginepaths.WorkerPlacementFolderOf(root) == "" {
		return true, nil
	}
	folder, found, err := BranchFolder(stateRoot, root)
	return found && Reachable(folder), err
}

// A failed save can follow the registry rename. A fallback could then
// prepare the same job at a second address.
var errReservation = errors.New("could not commit worker placement")

// reserve binds a branch before its probe can share the folder. The
// registry lock also excludes a last user's cleanup while we read the marker.
func reserve(ctx context.Context, req Request, path string, kind Kind) (Decision, error) {
	if req.ProjectKey == "" || req.JobID == "" {
		return Decision{}, errors.New("worker placement requires a project and job")
	}
	if volumeIgnoresOwnership(filepath.Dir(path)) {
		return Decision{}, ErrVolumeIgnoresOwnership
	}
	var decision Decision
	err := mutate(ctx, req.StateRoot, func(registry *Registry) error {
		folder, setup, err := registry.resolveFolder(req.StateRoot, path, kind)
		if err != nil {
			return err
		}
		key := BranchKey(req.ProjectKey, req.JobID)
		prior, present := registry.Branches[key]
		if present && prior != folder.ID {
			return fmt.Errorf("branch %s already belongs to another folder", key)
		}
		if setup != folderReady {
			if err := save(req.StateRoot, *registry); err != nil {
				return errors.Join(errReservation, err)
			}
			created, err := folder.initialize(ctx, req.StateRoot, setup == folderInterrupted)
			if err != nil {
				if created {
					return err
				}
				if cleanup := registry.dropFolder(req.StateRoot, folder.ID); cleanup != nil {
					return errors.Join(errReservation, err, cleanup)
				}
				if errors.Is(err, fs.ErrExist) {
					return errors.Join(errReservation, ErrFolderUnrecognized, err)
				}
				return err
			}
		}
		registry.Branches[key] = folder.ID
		if err := save(req.StateRoot, *registry); err != nil {
			return errors.Join(errReservation, err)
		}
		decision = Decision{Base: folder.BranchesRoot(), Folder: &folder}
		if !present {
			decision.reservedBranch = key
		}
		root, err := OpenFolder(folder)
		if err != nil {
			return errors.Join(errReservation, err)
		}
		defer func() { _ = root.Close() }()
		if err := root.Mkdir(enginepaths.WorkerBranchesDirName, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return errors.Join(errReservation, err)
		}
		base, err := fspath.OpenDirectory(root, enginepaths.WorkerBranchesDirName, nil)
		if err != nil {
			return errors.Join(errReservation, err)
		}
		if err := base.Close(); err != nil {
			return errors.Join(errReservation, err)
		}
		return nil
	})
	if err != nil {
		return Decision{}, errors.Join(err, decision.Rollback(ctx, req.StateRoot))
	}
	return decision, nil
}

type folderSetup uint8

const (
	folderReady folderSetup = iota
	folderNew
	folderInterrupted
)

// An idle record permits cleanup of an interrupted first write. Its
// marker may still be on another disk, so only a marker supplies an ID.
func (r *Registry) resolveFolder(stateRoot, path string, kind Kind) (Folder, folderSetup, error) {
	m, err := readMarker(path)
	missing := errors.Is(err, fs.ErrNotExist)
	switch {
	case missing:
		setup := folderNew
		if _, err := os.Lstat(path); err == nil {
			if !r.hasIdleFolder(path) {
				return Folder{}, folderReady, fmt.Errorf("%w: no marker in %s", ErrFolderUnrecognized, path)
			}
			setup = folderInterrupted
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Folder{}, folderReady, err
		}
		folder := Folder{ID: uuid.NewString(), Path: path, VolumeRoot: filepath.Dir(path), Kind: kind}
		r.Folders = append(r.Folders, folder)
		return folder, setup, nil
	case errors.Is(err, ErrFolderNotPrivate):
		return Folder{}, folderReady, err
	case err != nil:
		return Folder{}, folderReady, fmt.Errorf("%w: unreadable marker in %s: %w", ErrFolderUnrecognized, path, err)
	case m.StateKey != enginepaths.ProjectKey(stateRoot) || m.ID == "":
		return Folder{}, folderReady, fmt.Errorf("%w: another installation in %s", ErrFolderUnrecognized, path)
	}
	folder := Folder{ID: m.ID, Path: path, VolumeRoot: filepath.Dir(path), Kind: kind}
	for i, old := range r.Folders {
		if old.ID == m.ID {
			r.Folders[i] = folder
			return folder, folderReady, nil
		}
	}
	r.Folders = append(r.Folders, folder)
	return folder, folderReady, nil
}

func (r Registry) hasIdleFolder(path string) bool {
	for _, old := range r.Folders {
		if old.Path == path && !r.inUse(old.ID) {
			return true
		}
	}
	return false
}

// Once the directory exists, retain its registration even if publishing
// the marker fails. A fresh attempt must recognize any partial write.
func (f Folder) initialize(ctx context.Context, stateRoot string, repair bool) (created bool, err error) {
	if repair {
		if filepath.Base(f.Path) != enginepaths.WorkerPlacementDirName(os.Getuid(), stateRoot) {
			return false, ErrFolderUnrecognized
		}
		if err := removeFirstWrite(f.Path); err != nil {
			return false, err
		}
	}
	if err := os.Mkdir(f.Path, 0o700); err != nil {
		return false, err
	}
	root, err := openPrivateFolder(f.Path, os.Geteuid())
	if err != nil {
		return true, err
	}
	defer func() { _ = root.Close() }()
	if err := writeMarker(root, f.ID, stateRoot); err != nil {
		return true, err
	}
	if m, err := markerIn(root); err != nil || m.ID != f.ID {
		return true, ErrFolderNotPrivate
	}
	if err := excludeFromBackupsAndIndexing(root); err != nil {
		slog.WarnContext(ctx, "exclude worker placement folder from backups and indexing", "path", f.Path, "err", err)
	}
	return true, nil
}

func writeExclusions(folder *os.Root) error {
	var errs []error
	for name, content := range exclusionFiles() {
		errs = append(errs, writeFolderFile(folder, name, []byte(content)))
	}
	return errors.Join(errs...)
}
