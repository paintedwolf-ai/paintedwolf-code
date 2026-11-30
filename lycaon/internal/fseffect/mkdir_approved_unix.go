//go:build darwin || linux

package fseffect

import (
	"os"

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

// CreateApprovedFile publishes a private empty file at one reviewed absent
// name. It never replaces a file published after the review.
func CreateApprovedFile(loc Location, expectedParent string) (string, error) {
	if expectedParent == "" {
		return "", ErrInvalidPath
	}
	parent, err := openReplacementParent(ReplaceRequest{Location: loc, ExpectedParentIdentity: expectedParent})
	if err != nil {
		return "", err
	}
	defer parent.close()
	if err := verifyReviewedParent(loc, parent); err != nil {
		return "", err
	}
	fd, err := unix.Openat(parent.fd, parent.name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return "", err
	}
	file := os.NewFile(uintptr(fd), parent.name)
	defer func() { _ = file.Close() }()
	return fspath.FileIdentity(file)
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
