//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// exclusiveRenameUnavailable reports a filesystem with neither exclusive
// renames nor hard links, such as FAT and exFAT on macOS.
func exclusiveRenameUnavailable(err error) bool {
	for _, unsupported := range []error{unix.ENOTSUP, unix.EOPNOTSUPP, unix.EINVAL, unix.ENOSYS} {
		if errors.Is(err, unsupported) {
			return true
		}
	}
	return false
}

// createInPlace copies a file into the parent's name, which it creates
// exclusively, and removes the original. finish settles the copy, given both
// files and the digest of what was copied. A plain rename could replace a file
// another program saves there, so nothing is renamed over the name. Once the new
// file holds something it is never removed: another program can open it by its
// name, and nothing shows whose bytes it holds then.
func createInPlace(from, parent *openedParent, buffer []byte, finish func(in, out int, digest string) error) (PublicationState, error) {
	in, err := unix.Openat(from.fd, from.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return PublicationNotCommitted, err
	}
	source := os.NewFile(uintptr(in), from.name)
	defer func() { _ = source.Close() }()
	out, err := unix.Openat(parent.fd, parent.name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return PublicationNotCommitted, err
	}
	defer func() { _ = unix.Close(out) }()
	hasher := sha256.New()
	written, err := io.CopyBuffer(io.MultiWriter(fdWriter(out), hasher), struct{ io.Reader }{source}, buffer)
	if err == nil {
		err = finish(in, out, hex.EncodeToString(hasher.Sum(nil)))
	}
	// Identities are compared only now: a FAT file changes its inode number with its first byte.
	var created, current unix.Stat_t
	createdErr, currentErr := unix.Fstat(out, &created), unix.Fstatat(parent.fd, parent.name, &current, unix.AT_SYMLINK_NOFOLLOW)
	removed := errors.Is(currentErr, unix.ENOENT)
	if createdErr != nil || currentErr != nil && !removed {
		// Without both answers the name may well hold this file.
		err = errors.Join(err, createdErr, currentErr)
		if written == 0 {
			return PublicationNotCommitted, err
		}
		return PublicationIncomplete, err
	}
	ours := !removed && created.Dev == current.Dev && created.Ino == current.Ino
	switch {
	case !ours && err == nil:
		return PublicationNotCommitted, unix.EEXIST
	case !ours:
		return PublicationNotCommitted, err
	case err != nil && written == 0 && current.Size == 0:
		_ = unix.Unlinkat(parent.fd, parent.name, 0)
		return PublicationNotCommitted, err
	case err != nil:
		return PublicationIncomplete, err
	}
	_ = unix.Unlinkat(from.fd, from.name, 0)
	return PublicationReplaced, nil
}

// moveToFreeName moves an entry to a name nothing holds. Without exclusive
// renames a folder can still take an empty folder's place, because a rename
// never replaces one that holds something. A file moves by a copy, which gives
// it a new identity, so one that must keep its identity does not move there.
func moveToFreeName(from, to *openedParent, keepIdentity bool) error {
	err := renameNoReplace(from.fd, from.name, to.fd, to.name)
	if !exclusiveRenameUnavailable(err) {
		return err
	}
	var source unix.Stat_t
	if statErr := unix.Fstatat(from.fd, from.name, &source, unix.AT_SYMLINK_NOFOLLOW); statErr != nil {
		return statErr
	}
	switch kind := source.Mode & unix.S_IFMT; {
	case kind == unix.S_IFDIR:
		return moveOverNewFolder(from, to)
	case kind == unix.S_IFREG && !keepIdentity:
		return moveByCopy(from, to)
	}
	return err
}

func moveOverNewFolder(from, to *openedParent) error {
	if err := unix.Mkdirat(to.fd, to.name, 0o700); err != nil {
		return err
	}
	err := unix.Renameat(from.fd, from.name, to.fd, to.name)
	if err != nil {
		_ = unix.Unlinkat(to.fd, to.name, unix.AT_REMOVEDIR)
	}
	return err
}

func moveByCopy(from, to *openedParent) error {
	state, err := createInPlace(from, to, nil, func(in, out int, _ string) error {
		if err := copyAttributes(in, out); err != nil {
			return err
		}
		var copied, saved, current unix.Stat_t
		if err := unix.Fstat(in, &copied); err != nil {
			return err
		}
		if err := unix.Fchmod(out, uint32(copied.Mode)&0o7777); err != nil {
			return err
		}
		if err := errors.Join(fsyncFD(out), unix.Fstat(out, &saved)); err != nil {
			return err
		}
		if err := unix.Fstatat(from.fd, from.name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if copied.Dev != current.Dev || copied.Ino != current.Ino || saved.Size != current.Size {
			return ErrPredicateChanged
		}
		return nil
	})
	if state == PublicationIncomplete {
		return fmt.Errorf("%s was left incomplete: %w", to.name, err)
	}
	return err
}

// RenameToFree moves an entry beneath root to a free name. A taken name returns
// os.ErrExist. The caller synchronizes the folders.
func RenameToFree(root *os.Root, from, to string) error {
	source, err := root.Open(filepath.Dir(from))
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	destination, err := root.Open(filepath.Dir(to))
	if err != nil {
		return err
	}
	defer func() { _ = destination.Close() }()
	return moveToFreeName(&openedParent{fd: int(source.Fd()), name: filepath.Base(from)}, &openedParent{fd: int(destination.Fd()), name: filepath.Base(to)}, false)
}

// copyAttributes keeps extended attributes where the filesystem has them.
func copyAttributes(in, out int) error {
	size, err := unix.Flistxattr(in, nil)
	if err != nil || size == 0 {
		return attributeError(err)
	}
	names := make([]byte, size)
	if size, err = unix.Flistxattr(in, names); err != nil {
		return attributeError(err)
	}
	for name := range strings.SplitSeq(strings.TrimRight(string(names[:size]), "\x00"), "\x00") {
		size, err := unix.Fgetxattr(in, name, nil)
		if err != nil {
			return err
		}
		value := make([]byte, size)
		if size, err = unix.Fgetxattr(in, name, value); err != nil {
			return err
		}
		if err := unix.Fsetxattr(out, name, value[:size], 0); err != nil {
			return attributeError(err)
		}
	}
	return nil
}

func attributeError(err error) error {
	if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) {
		return nil
	}
	return err
}
