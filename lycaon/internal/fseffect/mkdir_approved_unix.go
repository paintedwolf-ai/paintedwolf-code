//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// MkdirApproved creates one private directory under the reviewed parent.
func MkdirApproved(loc Location, expectedParent string) (string, func(), error) {
	if expectedParent == "" {
		return "", nil, ErrInvalidPath
	}
	parent, err := openParent(loc, false, 0)
	if err != nil {
		return "", nil, err
	}
	defer parent.close()
	actualParent, err := parentDirectoryIdentity(parent)
	if err != nil || actualParent != expectedParent {
		return "", nil, ErrPostcondition
	}
	if err := unix.Mkdirat(parent.fd, parent.name, 0o700); err != nil {
		return "", nil, err
	}
	identity, err := approvedDirectoryIdentity(parent)
	if err != nil {
		return "", nil, err
	}
	undo := func() {
		live, err := openParent(loc, false, 0)
		if err != nil {
			return
		}
		defer live.close()
		parentID, err := parentDirectoryIdentity(live)
		if err != nil || parentID != expectedParent {
			return
		}
		id, err := approvedDirectoryIdentity(live)
		if err == nil && id == identity {
			_ = unix.Unlinkat(live.fd, live.name, unix.AT_REMOVEDIR)
		}
	}
	if err := fsyncFD(parent.fd); err != nil {
		undo()
		return "", nil, err
	}
	return identity, undo, nil
}

// CreateApprovedFile publishes an empty file at one reviewed absent name with
// the requested mode (subject to the process umask). It never replaces a file
// published after the review. The returned undo removes the file only if its
// parent and entry identity still match and it remains empty.
func CreateApprovedFile(loc Location, expectedParent string, mode os.FileMode) (string, func(), error) {
	if expectedParent == "" {
		return "", nil, ErrInvalidPath
	}
	if mode == 0 {
		mode = 0o600
	}
	parent, err := openReplacementParent(ReplaceRequest{Location: loc, ExpectedParentIdentity: expectedParent})
	if err != nil {
		return "", nil, err
	}
	defer parent.close()
	if err := verifyReviewedParent(loc, parent); err != nil {
		return "", nil, err
	}
	fd, err := unix.Openat(parent.fd, parent.name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, uint32(mode.Perm()))
	if err != nil {
		return "", nil, err
	}
	file := os.NewFile(uintptr(fd), parent.name)
	identity, idErr := fspath.FileIdentity(file)
	closeErr := file.Close()
	if idErr != nil {
		return "", nil, idErr
	}
	if closeErr != nil {
		return "", nil, closeErr
	}
	undo := func() {
		live, err := openParent(loc, false, 0)
		if err != nil {
			return
		}
		defer live.close()
		parentID, err := parentDirectoryIdentity(live)
		if err != nil || parentID != expectedParent {
			return
		}
		checkFD, err := unix.Openat(live.fd, live.name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			return
		}
		checkFile := os.NewFile(uintptr(checkFD), live.name)
		info, statErr := checkFile.Stat()
		liveID, liveIDErr := fspath.FileIdentity(checkFile)
		_ = checkFile.Close()
		if statErr == nil && liveIDErr == nil && info.Mode().IsRegular() && liveID == identity && info.Size() == 0 {
			_ = unix.Unlinkat(live.fd, live.name, 0)
		}
	}
	if err := fsyncFD(parent.fd); err != nil {
		undo()
		return "", nil, err
	}
	return identity, undo, nil
}

// OpenApprovedFileRead returns the reviewed regular inode before delivering
// any bytes. Both its parent and its final entry must match the review.
func OpenApprovedFileRead(loc Location, expectedParent, expectedEntry string) (*os.File, error) {
	if expectedParent == "" || expectedEntry == "" {
		return nil, ErrInvalidPath
	}
	parent, err := openReplacementParent(ReplaceRequest{Location: loc, ExpectedParentIdentity: expectedParent})
	if err != nil {
		return nil, err
	}
	defer parent.close()
	if err := verifyReviewedParent(loc, parent); err != nil {
		return nil, err
	}
	fd, err := unix.Openat(parent.fd, parent.name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), parent.name)
	info, err := file.Stat()
	if err == nil && info.Mode().IsRegular() {
		var identity string
		identity, err = fspath.FileIdentity(file)
		if err == nil && identity == expectedEntry {
			return file, nil
		}
	}
	_ = file.Close()
	if err == nil {
		err = ErrPredicateChanged
	}
	return nil, err
}

func approvedDirectoryIdentity(parent *openedParent) (string, error) {
	fd, err := unix.Openat(parent.fd, parent.name, unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), parent.name)
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if info.Mode().Perm() != 0o700 {
		return "", ErrPostcondition
	}
	return fspath.FileIdentity(file)
}

// InspectApprovedDirectory opens dir using the same symlink-safe ancestor walk
// and O_RDONLY|O_DIRECTORY open requirements as revalidateCheckedPath, without
// mutating the filesystem, and returns its platform identity via fstat on the
// held open descriptor so a 0400 read-only directory succeeds without requiring
// search (+x) permission on itself.
func InspectApprovedDirectory(dir string) (string, error) {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir {
		return "", ErrInvalidPath
	}
	root, err := walkRootNoFollow(dir, dir, unix.O_RDONLY)
	if err != nil {
		return "", err
	}
	fd := root.fd
	root.fd = -1
	file := os.NewFile(uintptr(fd), dir)
	defer func() { _ = file.Close() }()
	return fspath.FileIdentity(file)
}

// InspectApprovedCreationParent opens parent using the same symlink-safe
// ancestor walk, O_RDONLY|O_DIRECTORY open, "." lookup, and effective
// write+search creation-eligibility check as MkdirApproved and
// CreateApprovedFile, without mutating the filesystem, and returns its
// platform identity from the held open descriptor.
func InspectApprovedCreationParent(parent string) (string, error) {
	if !filepath.IsAbs(parent) || filepath.Clean(parent) != parent {
		return "", ErrInvalidPath
	}
	root, err := walkRootNoFollow(parent, parent, unix.O_RDONLY)
	if err != nil {
		return "", err
	}
	defer root.close()
	if err := unix.Faccessat(root.fd, ".", unix.W_OK|unix.X_OK, unix.AT_EACCESS); err != nil {
		if !errors.Is(err, unix.ENOSYS) && !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.EINVAL) {
			return "", err
		}
	}
	return fspath.EntryIdentityAt(root.fd, ".")
}
