package checkpoint

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
)

func (tree *promotionTargets) ensureTargetParents(root *targetRoot, path layeredfs.QualifiedPath) error {
	var missing []string
	for parent := filepath.Dir(path.Rel); parent != "."; parent = filepath.Dir(parent) {
		info, err := root.Stat(parent)
		if err == nil {
			if !info.IsDir() {
				return ErrStalePreviewTargetChanged
			}
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		missing = append(missing, parent)
	}
	for index := len(missing) - 1; index >= 0; index-- {
		parent := layeredfs.QualifiedPath{RootID: path.RootID, Rel: missing[index]}
		if err := tree.makeTargetDirectory(root, parent, 0755, nil); err != nil {
			return err
		}
	}
	return nil
}

func (tree *promotionTargets) makeTargetDirectory(root *targetRoot, path layeredfs.QualifiedPath, mode os.FileMode, attrs map[string][]byte) error {
	if err := tree.ensureTargetParents(root, path); err != nil {
		return err
	}
	if info, err := root.Lstat(path.Rel); err == nil {
		if !info.IsDir() {
			return ErrStalePreviewTargetChanged
		}
		file, err := root.Open(path.Rel)
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		// Existing directories retain unmodified attributes and children.
		if info.Mode().Perm()&0o200 == 0 && len(attrs) > 0 {
			_ = file.Chmod(info.Mode().Perm() | 0o200)
		}
		if err := applyFileXattrs(file, attrs); err != nil {
			return err
		}
		if err := file.Chmod(mode); err != nil {
			return err
		}
		if tree.recordPostimage != nil {
			if err := tree.recordPostimage(path, file); err != nil {
				return err
			}
		}
		return fssync.File(file)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return createStagedTargetDirectory(root, path, mode, attrs, tree.recordPostimage)
}

func createStagedTargetDirectory(
	root *targetRoot,
	path layeredfs.QualifiedPath,
	mode os.FileMode,
	attrs map[string][]byte,
	recordPostimage func(layeredfs.QualifiedPath, *os.File) error,
) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	temp := filepath.Join(filepath.Dir(path.Rel), ".checkpoint-"+hex.EncodeToString(nonce[:]))
	defer fseffect.HoldStagingBeside(filepath.Join(root.Name(), filepath.Dir(path.Rel)), filepath.Base(temp))()
	if err := root.Mkdir(temp, mode|0o700); err != nil {
		return err
	}
	file, err := root.Open(temp)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	identity, err := file.Stat()
	if err != nil {
		return err
	}
	published := false
	defer func() {
		if !published {
			if current, err := root.Lstat(temp); err == nil && os.SameFile(identity, current) {
				_ = root.Remove(temp)
			}
		}
	}()
	if err := applyFileXattrs(file, attrs); err != nil {
		return err
	}
	if err := file.Chmod(mode); err != nil {
		return err
	}
	if err := fssync.File(file); err != nil {
		return err
	}
	if recordPostimage != nil {
		if err := recordPostimage(path, file); err != nil {
			return err
		}
	}
	if _, err := root.Lstat(path.Rel); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return ErrStalePreviewTargetChanged
	}
	if err := root.Rename(temp, path.Rel); err != nil {
		return err
	}
	published = true
	parent, err := root.Open(filepath.Dir(path.Rel))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return fssync.File(parent)
}

// promotionTargets owns descriptor-confined reads, staged writes and namespace effects.
// Publication hooks are installed and read only under Promoter.applyMu.
type promotionTargets struct {
	store           *Store
	roots           map[string]string
	recordPostimage func(layeredfs.QualifiedPath, *os.File) error
	observe         operationObserver
	// folding replaces the probe of how a folder's volume compares names.
	folding func(dir string) (folding layeredfs.NameFolding, known bool)

	mu    sync.Mutex
	held  map[string]*targetRoot
	holds int
}
