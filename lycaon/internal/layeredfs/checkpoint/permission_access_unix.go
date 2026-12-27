//go:build darwin || linux

package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"golang.org/x/sys/unix"
)

func managedFolder(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

func openRecordedTarget(root *targetRoot, t targetUndo) (*targetUndo, error) {
	chain := fspath.ParentChain{Root: root.root}
	defer chain.Close()
	dir, err := chain.Parent(t.Path.Rel, false)
	if err != nil || dir == nil {
		return nil, err
	}
	parent, err := dir.Open(".")
	if isAbsent(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	fd, name := int(parent.Fd()), filepath.Base(t.Path.Rel)
	id, err := fspath.EntryIdentityAt(fd, name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	match := func(image targetImage, record string) bool {
		return fspath.SameEntryAcrossRestart(record, id) &&
			((image.Kind == layeredfs.EntryRegular && st.Mode&unix.S_IFMT == unix.S_IFREG) || (image.Kind == layeredfs.EntryDirectory && st.Mode&unix.S_IFMT == unix.S_IFDIR)) && (os.FileMode(st.Mode).Perm() == image.Mode || os.FileMode(st.Mode).Perm() == image.workingMode())
	}
	if !match(t.After, t.AfterID) {
		if !match(t.Before, t.BeforeID) {
			return nil, nil
		}
		t.After, t.AfterID = t.Before, t.BeforeID
	}
	if os.FileMode(st.Mode).Perm() == t.After.workingMode() {
		return &t, nil
	}
	if err := openPermissions(fd, name, id, t.After); err != nil {
		return nil, err
	}
	return &t, nil
}

func verifyOpened(file *os.File, id string, mode os.FileMode) error {
	held, err := fspath.FileIdentity(file)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if held != id || info.Mode().Perm() != mode {
		return ErrStalePreviewTargetChanged
	}
	return fssync.File(file)
}
