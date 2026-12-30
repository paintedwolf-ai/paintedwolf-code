package checkpoint

import (
	"errors"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

func openPermissions(parent int, name, id string, image targetImage) error {
	current, err := fspath.EntryIdentityAt(parent, name)
	if err != nil {
		return err
	}
	if current != id {
		return ErrStalePreviewTargetChanged
	}
	if err := unix.Fchmodat(parent, name, uint32(image.workingMode()), unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	fd, err := unix.Openat(parent, name, unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_RDONLY, 0)
	if err == nil {
		file := os.NewFile(uintptr(fd), name)
		defer func() { _ = file.Close() }()
		err = verifyOpened(file, id, image.workingMode())
	}
	if err == nil {
		return nil
	}
	current, readErr := fspath.EntryIdentityAt(parent, name)
	if readErr != nil {
		return errors.Join(err, readErr)
	}
	if current != id {
		return errors.Join(err, ErrStalePreviewTargetChanged)
	}
	return errors.Join(err, unix.Fchmodat(parent, name, uint32(image.Mode), unix.AT_SYMLINK_NOFOLLOW))
}
