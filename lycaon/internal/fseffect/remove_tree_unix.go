//go:build darwin || linux

package fseffect

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// RemoveTreeGuarded removes a quarantined entry through held directory descriptors.
// Remove deletes the entry at loc after proving it is still expected.
func (r TreeRemoval) Remove(loc Location, expected string) error {
	parent, err := openParent(loc, false, 0)
	if err != nil {
		return err
	}
	defer parent.close()
	identity, err := fspath.EntryIdentityAt(parent.fd, parent.name)
	if err != nil {
		return err
	}
	if !fspath.SameEntryAcrossRestart(expected, identity) {
		return ErrPostcondition
	}
	if err := r.removeAt(parent.fd, parent.name, filepath.Join(loc.Root, loc.Rel)); err != nil {
		return err
	}
	return fsyncFD(parent.fd)
}

func (r TreeRemoval) removeAt(parent int, name, path string) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		if err := r.beforeEntry(path); err != nil {
			return err
		}
		return unix.Unlinkat(parent, name, 0)
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	dir := os.NewFile(uintptr(fd), name)
	defer func() { _ = dir.Close() }()
	var opened unix.Stat_t
	if err := unix.Fstat(fd, &opened); err != nil {
		return err
	}
	if stat.Dev != opened.Dev || stat.Ino != opened.Ino {
		return ErrPostcondition
	}
	// The destination retains the quarantined tree.
	if opened.Mode&0o700 != 0o700 {
		if err := unix.Fchmod(fd, uint32(opened.Mode)|0o700); err != nil {
			return err
		}
	}
	var kept error
	for {
		names, err := dir.Readdirnames(256)
		for _, child := range names {
			if err := r.keep(&kept, r.removeAt(fd, child, filepath.Join(path, child))); err != nil {
				return err
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.Join(kept, err)
		}
	}
	if kept != nil {
		return kept
	}
	if err := fsyncFD(fd); err != nil {
		return err
	}
	if err := r.beforeEntry(path); err != nil {
		return err
	}
	return unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
}
