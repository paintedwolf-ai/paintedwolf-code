//go:build darwin || linux

package fseffect

import (
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// MkdirApproved creates one directory under the reviewed parent, with mode as
// the process umask narrows it. It never replaces or enters an existing entry.
func MkdirApproved(loc Location, expectedParent string, mode os.FileMode) (string, func(), error) {
	if expectedParent == "" {
		return "", nil, ErrInvalidPath
	}
	parent, err := openParent(loc, false, 0)
	if err != nil {
		return "", nil, err
	}
	defer parent.close()
	actualParent, err := parentDirectoryIdentity(parent)
	if err != nil || !fspath.SameEntryAcrossRestart(expectedParent, actualParent) {
		return "", nil, ErrPostcondition
	}
	if err := unix.Mkdirat(parent.fd, parent.name, uint32(mode.Perm())); err != nil {
		return "", nil, err
	}
	identity, err := approvedDirectoryIdentity(parent, mode)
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
		if err != nil || !fspath.SameEntryAcrossRestart(expectedParent, parentID) {
			return
		}
		id, err := approvedDirectoryIdentity(live, mode)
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
		if err != nil || !fspath.SameEntryAcrossRestart(expectedParent, parentID) {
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
		if err == nil && fspath.SameEntryAcrossRestart(expectedEntry, identity) {
			return file, nil
		}
	}
	_ = file.Close()
	if err == nil {
		err = ErrPredicateChanged
	}
	return nil, err
}

func approvedDirectoryIdentity(parent *openedParent, mode os.FileMode) (string, error) {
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
	if info.Mode().Perm()&^mode != 0 {
		return "", ErrPostcondition
	}
	return fspath.FileIdentity(file)
}
