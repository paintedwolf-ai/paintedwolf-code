//go:build darwin || linux

package declindex

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// OpenNoFollowDirectory opens name relative to root as a directory without
// following symlinks in any path component and without blocking on named pipes.
func OpenNoFollowDirectory(root *os.Root, name string) (*os.File, error) {
	clean := filepath.ToSlash(filepath.Clean(name))
	if clean == "." || clean == "" {
		return root.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	}
	if !strings.Contains(clean, "/") {
		if clean == ".." {
			return nil, os.ErrPermission
		}
		file, err := root.OpenFile(filepath.FromSlash(clean), os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
		if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return nil, os.ErrInvalid
		}
		return file, err
	}
	current, err := root.OpenFile(".", os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	components := strings.Split(clean, "/")
	for _, component := range components {
		if component == "" || component == "." || component == ".." {
			_ = current.Close()
			return nil, os.ErrPermission
		}
		fd, openErr := unix.Openat(int(current.Fd()), component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = current.Close()
		if errors.Is(openErr, unix.ENOTDIR) || errors.Is(openErr, unix.ELOOP) {
			return nil, os.ErrInvalid
		}
		if openErr != nil {
			return nil, openErr
		}
		current = os.NewFile(uintptr(fd), component)
	}
	return current, nil
}
