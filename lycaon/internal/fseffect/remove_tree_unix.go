//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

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
	if err := r.removeAt(parent.fd, parent.name, ".", expected); err != nil {
		return err
	}
	return fsyncFD(parent.fd)
}

func (r TreeRemoval) removeAt(parent int, name, rel, expected string) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		if r.Entries == nil {
			return unix.Unlinkat(parent, name, 0)
		}
		return r.removePlannedLeaf(parent, name, rel, uint32(stat.Mode&unix.S_IFMT))
	}
	if !r.permitsDirectory(rel) {
		return ErrPostcondition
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
	if expected != "" {
		id, err := fspath.FileIdentity(dir)
		if err != nil {
			return err
		}
		if !fspath.SameEntryAcrossRestart(expected, id) {
			return ErrPostcondition
		}
	}
	if opened.Mode&0o700 != 0o700 {
		if err := unix.Fchmod(fd, uint32(opened.Mode)|0o700); err != nil {
			return err
		}
	}
	var kept error
	for {
		names, err := dir.Readdirnames(256)
		for _, child := range names {
			if err := r.keep(&kept, r.removeAt(fd, child, path.Join(rel, child), "")); err != nil {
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
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Dev != opened.Dev || stat.Ino != opened.Ino {
		return ErrPostcondition
	}
	return unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
}

func (r TreeRemoval) removePlannedLeaf(fd int, name, rel string, mode uint32) error {
	entry := r.Entries[rel]
	parent := &openedParent{fd: fd, name: name}
	switch {
	case entry.Kind == "file" && mode == unix.S_IFREG:
		return removeConditionally(parent, func(staged *openedParent) error {
			var st unix.Stat_t
			if err := unix.Fstatat(staged.fd, staged.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return err
			}
			if st.Mode&unix.S_IFMT != unix.S_IFREG {
				return ErrPostcondition
			}
			return entry.verifyFile(targetAt{parent: staged})
		})
	case entry.Kind == "symlink" && mode == unix.S_IFLNK:
		sum := sha256.Sum256([]byte(entry.Target))
		return removeLinkConditionally(parent, hex.EncodeToString(sum[:]))
	default:
		return ErrPostcondition
	}
}
