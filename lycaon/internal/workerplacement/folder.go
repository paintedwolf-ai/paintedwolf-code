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
)

const markerFileName = "placement.json"

// marker lives in the folder, so it travels with a volume that moves.
type marker struct {
	FormatVersion int    `json:"format_version"`
	ID            string `json:"id"`
	StateKey      string `json:"state_key"`
}

func readMarker(folder string) (marker, error) {
	raw, err := readPrivateFile(folder, markerFileName)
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

func writeMarker(folder, id, stateRoot string) error {
	raw, err := json.Marshal(marker{FormatVersion: registryFormat, ID: id, StateKey: enginepaths.ProjectKey(stateRoot)})
	if err != nil {
		return err
	}
	return writeFolderFile(filepath.Join(folder, markerFileName), raw)
}

func writeFolderFile(path string, raw []byte) error {
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.PathLocation(path),
		Source:   bytes.NewReader(raw),
		Mode:     0o600,
		DirMode:  0o700,
	})
	return err
}

// BranchAvailable checks the disk at use time. Resolving a saved address
// must still work while its disk is away, even if another disk is there.
func BranchAvailable(stateRoot, root string) (bool, error) {
	path := enginepaths.WorkerPlacementFolderOf(root)
	if path == "" {
		return true, nil
	}
	if stateRoot == "" {
		return false, nil
	}
	registry, err := Load(stateRoot)
	if err != nil {
		return false, err
	}
	key := BranchKey(filepath.Base(filepath.Dir(root)), filepath.Base(root))
	id, found := registry.Branches[key]
	if !found {
		return false, nil
	}
	folder, ok := registry.folder(id)
	if !ok {
		return false, fmt.Errorf("%w: unregistered branch folder %q", ErrUnknownRegistryFormat, id)
	}
	return folder.Path == path && filepath.Dir(filepath.Dir(root)) == folder.BranchesRoot() && Reachable(folder), nil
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
		folder, initialize, err := registry.resolveFolder(req.StateRoot, path, kind)
		if err != nil {
			return err
		}
		key := BranchKey(req.ProjectKey, req.JobID)
		prior, present := registry.Branches[key]
		if present && prior != folder.ID {
			return fmt.Errorf("branch %s already belongs to another folder", key)
		}
		if initialize {
			if err := folder.initialize(ctx, req.StateRoot); err != nil {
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
		if err := os.MkdirAll(decision.Base, 0o700); err != nil {
			return errors.Join(errReservation, err)
		}
		return nil
	})
	if err != nil {
		return Decision{}, errors.Join(err, decision.Rollback(ctx, req.StateRoot))
	}
	return decision, nil
}

// A mount point can serve several disks in turn. A marker identifies the
// disk's folder. Without it, only an idle registration can be reused.
func (r *Registry) resolveFolder(stateRoot, path string, kind Kind) (Folder, bool, error) {
	m, err := readMarker(path)
	missing := errors.Is(err, fs.ErrNotExist)
	switch {
	case missing:
		for _, old := range r.Folders {
			if old.Path == path && !r.inUse(old.ID) {
				return old, true, nil
			}
		}
		m.ID = uuid.NewString()
	case errors.Is(err, ErrFolderNotPrivate):
		return Folder{}, false, err
	case err != nil:
		return Folder{}, false, fmt.Errorf("placement marker is unreadable: %w: %w", fs.ErrPermission, err)
	case m.StateKey != enginepaths.ProjectKey(stateRoot) || m.ID == "":
		return Folder{}, false, fmt.Errorf("placement folder belongs to another installation: %w", fs.ErrPermission)
	}
	folder := Folder{ID: m.ID, Path: path, VolumeRoot: filepath.Dir(path), Kind: kind}
	for i, old := range r.Folders {
		if old.ID == m.ID {
			r.Folders[i] = folder
			return folder, false, nil
		}
	}
	r.Folders = append(r.Folders, folder)
	return folder, missing, nil
}

func (f Folder) initialize(ctx context.Context, stateRoot string) error {
	if err := os.Mkdir(f.Path, 0o700); err != nil {
		if !errors.Is(err, fs.ErrExist) || filepath.Base(f.Path) != enginepaths.WorkerPlacementDirName(os.Getuid(), stateRoot) {
			return err
		}
		if err := removeFirstWrite(f.Path); err != nil {
			return err
		}
		if err := os.Mkdir(f.Path, 0o700); err != nil {
			return err
		}
	}
	if err := verifyPrivateFolder(f.Path); err != nil {
		return err
	}
	if err := writeMarker(f.Path, f.ID, stateRoot); err != nil {
		return err
	}
	if !Reachable(f) {
		return ErrFolderNotPrivate
	}
	if err := excludeFromBackupsAndIndexing(f.Path); err != nil {
		slog.WarnContext(ctx, "exclude worker placement folder from backups and indexing", "path", f.Path, "err", err)
	}
	return nil
}

func writeExclusions(folder string) error {
	var errs []error
	for name, content := range exclusionFiles() {
		errs = append(errs, writeFolderFile(filepath.Join(folder, name), []byte(content)))
	}
	return errors.Join(errs...)
}
