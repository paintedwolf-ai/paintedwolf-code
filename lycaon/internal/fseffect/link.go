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

func platformLink(req LinkRequest) error {
	loc, err := cleanLocation(req.Location)
	if err != nil {
		return err
	}
	if req.Target == "" {
		return fmt.Errorf("symbolic link target is empty")
	}
	unlock := lockTarget(loc)
	defer unlock()
	root, err := os.OpenRoot(loc.Root)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	parentRel, name := filepath.Split(loc.Rel)
	parent, err := root.OpenRoot(filepath.Clean(parentRel))
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if _, err := parent.Lstat(name); err == nil && !req.Replace {
		return os.ErrExist
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if req.Replace {
		err = replaceWithLink(parent, filepath.Join(loc.Root, parentRel), name, req)
	} else {
		err = createLink(parent, name, req)
	}
	if err != nil {
		return err
	}
	return SyncDirectory(root, filepath.Clean(parentRel))
}

// createLink takes a free name: creating a link never replaces an entry.
func createLink(parent *os.Root, name string, req LinkRequest) error {
	if req.BeforeCommit != nil {
		if err := req.BeforeCommit(rootLinkTarget{root: parent, name: name}); err != nil {
			return err
		}
	}
	return parent.Symlink(req.Target, name)
}

func replaceWithLink(parent *os.Root, folder, name string, req LinkRequest) error {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	tmp := ".paintedwolf-link-" + hex.EncodeToString(random[:])
	cover, err := HoldStaged(folder, tmp, name)
	if err != nil {
		return err
	}
	defer cover.Retire()
	if err := parent.Symlink(req.Target, tmp); err != nil {
		return err
	}
	staged := true
	defer func() {
		if staged {
			_ = parent.Remove(tmp)
		}
	}()
	if req.BeforeCommit == nil {
		return parent.Rename(tmp, name)
	}
	noted, err := Note(parent, name)
	if err != nil {
		return err
	}
	if err := req.BeforeCommit(rootLinkTarget{root: parent, name: name}); err != nil {
		return err
	}
	staged = false // From here the staged name can hold another program's file.
	return ReplaceNoted(parent, tmp, name, noted, cover)
}
