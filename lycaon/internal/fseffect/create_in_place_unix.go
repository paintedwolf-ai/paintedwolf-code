//go:build darwin || linux

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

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

// createInPlace copies a staged file into the parent's name, which it creates
// exclusively, and removes the staged one. A plain rename could replace a file
// another program saves there, so nothing is renamed over the name. Once the new
// file holds something it is never removed: another program can open it by its
// name, and nothing shows whose bytes it holds then.
func createInPlace(parent *openedParent, staged string, mode uint32, want Result, buffer []byte, sync func(int) error) (PublicationState, error) {
	in, err := unix.Openat(parent.fd, staged, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return PublicationNotCommitted, err
	}
	source := os.NewFile(uintptr(in), staged)
	defer func() { _ = source.Close() }()
	out, err := unix.Openat(parent.fd, parent.name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return PublicationNotCommitted, err
	}
	defer func() { _ = unix.Close(out) }()
	hasher := sha256.New()
	written, err := io.CopyBuffer(io.MultiWriter(fdWriter(out), hasher), struct{ io.Reader }{source}, buffer)
	if err == nil && hex.EncodeToString(hasher.Sum(nil)) != want.SHA256 {
		err = fmt.Errorf("%w: staged bytes changed", ErrPostcondition)
	}
	if err == nil {
		err = unix.Fchmod(out, mode)
	}
	if err == nil {
		err = sync(out)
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
	_ = unix.Unlinkat(parent.fd, staged, 0)
	return PublicationReplaced, nil
}
