//go:build darwin || linux

package fseffect

import (
	"fmt"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
)

// LinkIntoStaging gives a regular file a second name through held parents. It never replaces an
// entry or follows a symlink. Unlike HardLink it flushes nothing: its caller flushes the staged
// tree before publishing it, so linking many files costs one flush per directory.
func LinkIntoStaging(from, to Location) error {
	source, err := openParent(from, existingParent, 0)
	if err != nil {
		return err
	}
	defer source.close()
	destination, err := openParent(to, makeParent, 0o700)
	if err != nil {
		return err
	}
	defer destination.close()
	return linkRegularAt(source.fd, source.name, destination.fd, destination.name)
}

// LinkRegularChild adds a name between two held directories. The caller
// holds both roots through publication and is responsible for durability.
func LinkRegularChild(from *os.Root, name string, to *os.Root, dest string) error {
	if !fspath.DirectChild(name) || !fspath.DirectChild(dest) {
		return ErrInvalidPath
	}
	src, err := from.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := to.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = dst.Close() }()
	return linkRegularAt(int(src.Fd()), name, int(dst.Fd()), dest)
}

func linkRegularAt(from int, name string, to int, dest string) error {
	var st unix.Stat_t
	if err := unix.Fstatat(from, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return &fs.PathError{Op: "stat link source", Path: name, Err: err}
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		return fmt.Errorf("%w: hard link source %s is not a regular file", ErrPostcondition, name)
	}
	if err := unix.Linkat(from, name, to, dest, 0); err != nil {
		return &fs.PathError{Op: "hard link", Path: dest, Err: err}
	}
	return nil
}
