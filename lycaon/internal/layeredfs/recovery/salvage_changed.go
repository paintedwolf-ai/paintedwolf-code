package recovery

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

const (
	// changedFilesDirName holds a materialized worker's changed paths inside its quarantine, by
	// root id and root-relative path. An affected path with nothing here was deleted, unless the
	// record names it as unkept.
	changedFilesDirName = "changed"
	// wholeTreeDirName holds a whole tree whose changes could not be listed.
	wholeTreeDirName = "tree"
)

// ChangedWorkingFile is one changed path of a materialized tree. An empty Source means the
// path no longer exists in the tree.
type ChangedWorkingFile struct {
	Path   layeredfs.QualifiedPath
	Source string
}

// PreserveChangedWorkingFiles retains the changed paths of a canceled materialized worker in
// its view's quarantine, under the same record and inventory as interrupted mounted work.
// Nothing else holds a materialized worker's unpromoted bytes once its tree is deleted.
// repositories names the folders of its repositories whose state no checkpoint holds.
func (c *Coordinator) PreserveChangedWorkingFiles(workspace WorkspaceID, round RoundID, viewID, diag string, changed []ChangedWorkingFile, repositories map[string]string) (*InterruptedWorkingRecord, error) {
	if len(changed) == 0 && len(repositories) == 0 {
		return nil, nil
	}
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: string(workspace), RoundID: round, ViewID: viewID, InterruptedPhase: PhaseRelease, Diagnostic: diag,
	}, func(staging string) (salvagedWork, error) {
		room := measureCopyRoom(staging)
		work := salvagedWork{op: "cancel", paths: make([]layeredfs.QualifiedPath, 0, len(changed))}
		for _, file := range changed {
			rel := filepath.Join(file.Path.RootID, filepath.FromSlash(file.Path.Rel))
			if file.Path.RootID == "" || file.Path.Rel == "" || !filepath.IsLocal(rel) {
				return work, fmt.Errorf("%w: changed path %q in root %q", ErrCorruptRecoveryMetadata, file.Path.Rel, file.Path.RootID)
			}
			work.paths = append(work.paths, file.Path)
			if file.Source == "" {
				continue
			}
			if err := retainEntry(c, &room, &work, file.Path, file.Source, staging, filepath.Join(changedFilesDirName, rel)); err != nil {
				return work, err
			}
		}
		written, err := copyRepositories(staging, repositories)
		work.bytes += written
		return work, err
	})
}

// RecordUnkeptSpecials names the pipes and sockets of a canceled copied worker whose other changes
// checkpointID holds. Nothing can keep them, so without the record they would vanish unnamed.
func (c *Coordinator) RecordUnkeptSpecials(workspace WorkspaceID, round RoundID, viewID, checkpointID string, specials []layeredfs.QualifiedPath) error {
	if len(specials) == 0 {
		return nil
	}
	_, err := preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: string(workspace), RoundID: round, ViewID: viewID, BaseCheckpointID: checkpointID, InterruptedPhase: PhaseRelease, Diagnostic: onlySpecialsDiagnostic,
	}, func(string) (salvagedWork, error) {
		return salvagedWork{op: "cancel", paths: specials, unkept: specials}, nil
	})
	return err
}

// PreserveWholeWorkingTree retains a canceled tree whose changes cannot be listed, so nothing
// can say which paths matter. The record says the scope is unknown.
func (c *Coordinator) PreserveWholeWorkingTree(workspace WorkspaceID, round RoundID, viewID, diag, tree string) (*InterruptedWorkingRecord, error) {
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: string(workspace), RoundID: round, ViewID: viewID, InterruptedPhase: PhaseRelease, Diagnostic: diag,
	}, func(staging string) (salvagedWork, error) {
		room := measureCopyRoom(staging)
		work := salvagedWork{op: "cancel", unknownScope: true}
		err := filepath.WalkDir(tree, func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(tree, path)
			if err != nil {
				return err
			}
			target := filepath.Join(wholeTreeDirName, rel)
			if entry.IsDir() {
				// A directory the worker closed must still open; the tree is about to go.
				if info, err := entry.Info(); err != nil {
					return err
				} else if info.Mode().Perm()&0o700 != 0o700 {
					if err := os.Chmod(path, info.Mode().Perm()|0o700); err != nil {
						return err
					}
				}
				return os.MkdirAll(filepath.Join(staging, target), 0o700)
			}
			return retainEntry(c, &room, &work, layeredfs.QualifiedPath{Rel: filepath.ToSlash(rel)}, path, staging, target)
		})
		return work, err
	})
}

// retainEntry keeps what a worker can have left at the path and notes in work how it was kept. A
// directory is kept as a directory only: its changed children are entries themselves.
func retainEntry(c *Coordinator, room *copyRoom, work *salvagedWork, path layeredfs.QualifiedPath, src, staging, rel string) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		link, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(staging, rel)), 0o700); err != nil {
			return err
		}
		_, err = fseffect.Link(fseffect.LinkRequest{Location: fseffect.Location{Root: staging, Rel: rel}, Target: link})
		return err
	case info.Mode().IsRegular():
		written, linked, err := retainRegularFile(c, room, src, staging, rel, info)
		work.bytes += written
		if linked {
			work.linked = append(work.linked, path)
		}
		return err
	case info.IsDir():
		return os.MkdirAll(filepath.Join(staging, rel), 0o700)
	default:
		work.unkept = append(work.unkept, path)
		return nil
	}
}

// copyRoom is what copies may still take from the volume. The last spaceReserveBytes stay free: the
// record of this retention and the canceled job's own row are written after the files.
type copyRoom struct {
	left, block uint64
	unknown     bool
}

func measureCopyRoom(dir string) copyRoom {
	f, err := os.Open(dir)
	if err != nil {
		return copyRoom{unknown: true}
	}
	defer func() { _ = f.Close() }()
	volume, err := fseffect.VolumeOf(f, dir)
	if err != nil {
		return copyRoom{unknown: true}
	}
	room := copyRoom{block: volume.BlockSize}
	if free := volume.Available * volume.BlockSize; free > spaceReserveBytes {
		room.left = free - spaceReserveBytes
	}
	return room
}

// take sets aside whole blocks for a file of size bytes and its entry.
func (r *copyRoom) take(size int64) bool {
	if r.unknown {
		return true
	}
	need := uint64(max(size, 0)) + 2*r.block
	if need > r.left {
		return false
	}
	r.left -= need
	return true
}

// retainRegularFile copies, so a later write to the working file cannot change the retained record. A
// full disk or an unreadable file must not stop a cancel. There it links the file and reports linked: that
// needs neither room nor read permission but shares any later write in place.
func retainRegularFile(c *Coordinator, room *copyRoom, src, staging, rel string, info fs.FileInfo) (size int64, linked bool, err error) {
	copyErr := error(syscall.ENOSPC)
	if room.take(info.Size()) {
		var written int64
		written, copyErr = copyRetainedFile(c, src, staging, rel, info)
		if copyErr == nil || !copyImpossible(copyErr) {
			return written, false, copyErr
		}
		// What a failed copy wrote holds the name the link needs.
		if err := os.Remove(filepath.Join(staging, rel)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return 0, false, errors.Join(copyErr, err)
		}
	}
	if err := injectFault(c, PhaseRelease, "link_changed_file"); err != nil {
		return 0, false, errors.Join(copyErr, err)
	}
	if err := fseffect.LinkIntoStaging(fseffect.PathLocation(src), fseffect.Location{Root: staging, Rel: rel}); err != nil {
		return 0, false, errors.Join(copyErr, err)
	}
	return info.Size(), true, nil
}

// copyImpossible reports a full disk or a file that cannot be read.
func copyImpossible(err error) bool {
	for _, cause := range []error{syscall.ENOSPC, syscall.EDQUOT, fs.ErrPermission, syscall.EIO} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return false
}

func copyRetainedFile(c *Coordinator, src, staging, rel string, info fs.FileInfo) (int64, error) {
	if err := injectFault(c, PhaseRelease, "copy_changed_file"); err != nil {
		return 0, err
	}
	dst := filepath.Join(staging, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return 0, err
	}
	written, err := copyWorkingFile(src, dst)
	if err != nil {
		return written, err
	}
	return written, os.Chmod(dst, info.Mode().Perm())
}
