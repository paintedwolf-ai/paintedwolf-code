package checkpoint

import (
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

func openPermissions(parent int, name, id string, image targetImage) error {
	fd, err := unix.Openat(parent, name, unix.O_CLOEXEC|unix.O_PATH|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	held := os.NewFile(uintptr(fd), name)
	defer func() { _ = held.Close() }()
	current, err := fspath.FileIdentity(held)
	if err != nil {
		return err
	}
	info, err := held.Stat()
	if err != nil {
		return err
	}
	if current != id || info.Mode().Perm() != image.Mode {
		return ErrStalePreviewTargetChanged
	}
	path := fmt.Sprintf("/proc/self/fd/%d", fd)
	if err := os.Chmod(path, image.workingMode()); err != nil {
		return err
	}
	file, err := os.Open(path)
	if err == nil {
		defer func() { _ = file.Close() }()
		err = verifyOpened(file, id, image.workingMode())
	}
	if err != nil {
		return errors.Join(err, os.Chmod(path, image.Mode))
	}
	return nil
}
