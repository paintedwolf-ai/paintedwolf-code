//go:build darwin || linux

package fseffect

import (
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
		return WithOutcome(PerhapsMade, treeWalkError(err))
	}
	return WithOutcome(Made, syncParentFD(parent.fd))
}

func (r *TreeRemoval) removeAt(parent int, name, rel, expected string) (result error) {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFDIR {
		if r.Entries != nil {
			return r.removePlannedLeaf(parent, name, rel, uint32(stat.Mode&unix.S_IFMT))
		}
		if expected == "" {
			return unix.Unlinkat(parent, name, 0)
		}
		// A selected root may itself be a leaf. Check the entry moved
		// aside, since the root name can change after Remove inspected it.
		return removeAtQuarantine(&openedParent{fd: parent, name: name}, "", func(staged *openedParent) error {
			actual, err := fspath.EntryIdentityAt(staged.fd, staged.name)
			if err != nil {
				return err
			}
			if !fspath.SameEntryAcrossRestart(expected, actual) {
				return ErrPostcondition
			}
			return nil
		})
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
	if r.Entries != nil && os.FileMode(opened.Mode).Perm() != r.Entries[rel].Mode {
		return ErrPostcondition
	}
	if opened.Mode&0o700 != 0o700 {
		if err := unix.Fchmod(fd, uint32(opened.Mode)|0o700); err != nil {
			return err
		}
		if r.Entries != nil {
			defer func() {
				if result != nil {
					result = errors.Join(result, unix.Fchmod(fd, uint32(opened.Mode)))
				}
			}()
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
	if err := syncParentFD(fd); err != nil {
		return err
	}
	if err := r.beforeUnlink(); err != nil {
		return err
	}
	if err := unix.Fstatat(parent, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Dev != opened.Dev || stat.Ino != opened.Ino {
		return ErrPostcondition
	}
	err = unix.Unlinkat(parent, name, unix.AT_REMOVEDIR)
	if errors.Is(err, unix.ENOTEMPTY) {
		return errors.Join(ErrPostcondition, err)
	}
	return err
}

func (r *TreeRemoval) removePlannedLeaf(fd int, name, rel string, mode uint32) error {
	entry := r.Entries[rel]
	parent := &openedParent{fd: fd, name: name}
	if !(entry.Kind == "file" && mode == unix.S_IFREG || entry.Kind == "symlink" && mode == unix.S_IFLNK) {
		return ErrPostcondition
	}
	verify := func(staged *openedParent) error {
		var st unix.Stat_t
		if err := unix.Fstatat(staged.fd, staged.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if uint32(st.Mode&unix.S_IFMT) != mode {
			return ErrPostcondition
		}
		if mode == unix.S_IFREG {
			if err := entry.verifyFile(targetAt{parent: staged}); err != nil {
				return err
			}
		} else {
			target, err := readLinkAt(staged.fd, staged.name)
			if err != nil {
				return err
			}
			if target != entry.Target {
				return ErrPostcondition
			}
		}
		if err := r.beforeUnlink(); err != nil {
			return err
		}
		var current unix.Stat_t
		if err := unix.Fstatat(staged.fd, staged.name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if current.Dev != st.Dev || current.Ino != st.Ino || current.Ctim != st.Ctim || current.Mtim != st.Mtim || current.Size != st.Size {
			return ErrPostcondition
		}
		return nil
	}
	var quarantine string
	if r.Nonce != "" {
		quarantine = path.Base(entry.RemovalPath(r.Nonce))
	}
	return removeAtQuarantine(parent, quarantine, verify)
}
