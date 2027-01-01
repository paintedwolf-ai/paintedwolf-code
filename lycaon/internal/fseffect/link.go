package fseffect

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

type rootLinkTarget struct {
	root *os.Root
	name string
}

// HardLinkRequest creates or atomically replaces a directory entry as a hard
// link to an existing regular file at Source without following symlinks.
type HardLinkRequest struct {
	Source       Location
	Location     Location
	DirMode      os.FileMode
	Replace      bool
	BeforeCommit func(Target) error
}

// HardLink creates or atomically replaces an entry as a hard link to Source.
func HardLink(req HardLinkRequest) error { return platformHardLink(req) }

// HardLinkUnavailable reports that the filesystem pair cannot hold a second
// name for the inode, as distinct from a failure of this particular link.
func HardLinkUnavailable(err error) bool {
	for _, cause := range []error{ErrUnsupported, syscall.EXDEV, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.EPERM, syscall.ENOSYS} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return false
}

func (t rootLinkTarget) Open() (*os.File, error)     { return t.root.Open(t.name) }
func (t rootLinkTarget) Lstat() (os.FileInfo, error) { return t.root.Lstat(t.name) }

func platformLink(req LinkRequest) (state PublicationState, err error) {
	loc, err := cleanLocation(req.Location)
	if err != nil {
		return PublicationNotCommitted, err
	}
	if req.Target == "" {
		return PublicationNotCommitted, fmt.Errorf("symbolic link target is empty")
	}
	unlock := lockTarget(loc)
	defer unlock()
	root, err := os.OpenRoot(loc.Root)
	if err != nil {
		return PublicationNotCommitted, err
	}
	defer func() { _ = root.Close() }()
	parentRel, name := filepath.Split(loc.Rel)
	parent, err := root.OpenRoot(filepath.Clean(parentRel))
	if err != nil {
		return PublicationNotCommitted, err
	}
	defer func() { _ = parent.Close() }()
	target := rootLinkTarget{root: parent, name: name}
	if _, err := parent.Lstat(name); err == nil && !req.Replace {
		return PublicationNotCommitted, os.ErrExist
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return PublicationNotCommitted, err
	}
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return PublicationNotCommitted, err
	}
	tmp := ".paintedwolf-link-" + hex.EncodeToString(random[:])
	if err := parent.Symlink(req.Target, tmp); err != nil {
		return PublicationNotCommitted, err
	}
	defer func() {
		if !errors.Is(err, errKeptAside) {
			_ = parent.Remove(tmp)
		}
	}()
	var check func() error
	if req.BeforeCommit != nil {
		check = func() error { return req.BeforeCommit(target) }
	}
	if !req.Replace {
		if check != nil {
			if err := check(); err != nil {
				return PublicationNotCommitted, err
			}
		}
		tmpRel := filepath.Join(filepath.Clean(parentRel), tmp)
		if err := RenameNoReplace(loc.Root, tmpRel, loc.Rel); err != nil {
			return PublicationNotCommitted, err
		}
	} else if err := publishLink(parent, tmp, name, check); err != nil {
		return PublicationNotCommitted, err
	}
	if err := SyncDirectory(root, filepath.Clean(parentRel)); err != nil {
		return PublicationReplaced, afterRename(err)
	}
	return PublicationDurable, nil
}
