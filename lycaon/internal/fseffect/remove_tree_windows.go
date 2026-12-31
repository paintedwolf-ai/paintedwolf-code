//go:build windows

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"unsafe"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/windows"
)

// Remove deletes the entry at loc after proving it is still expected.
func (r TreeRemoval) Remove(loc Location, expected string) error {
	parent, err := openWindowsParent(loc, false, true)
	if err != nil {
		return err
	}
	defer parent.close()
	handle, err := ntOpenLeaf(parent.handle, parent.name, windows.DELETE|windows.FILE_GENERIC_READ)
	if err != nil {
		return err
	}
	defer func() { _ = windows.CloseHandle(handle) }()
	identity, err := fspath.EntryIdentityHandle(handle)
	if err != nil {
		return err
	}
	if !fspath.SameEntryAcrossRestart(expected, identity) {
		return ErrPostcondition
	}
	if err := r.removeHandle(handle, "."); err != nil {
		return WithOutcome(PerhapsMade, treeWalkError(err))
	}
	return WithOutcome(Made, windows.FlushFileBuffers(parent.handle))
}

func (r *TreeRemoval) removeHandle(handle windows.Handle, rel string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		if !r.permitsDirectory(rel) {
			return ErrPostcondition
		}
		var duplicate windows.Handle
		process := windows.CurrentProcess()
		if err := windows.DuplicateHandle(process, handle, process, &duplicate, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
			return err
		}
		dir := os.NewFile(uintptr(duplicate), "quarantined directory")
		defer func() { _ = dir.Close() }()
		var kept error
		for {
			names, err := dir.Readdirnames(256)
			for _, name := range names {
				child, removeErr := ntOpenLeaf(handle, name, windows.DELETE|windows.FILE_GENERIC_READ)
				if removeErr == nil {
					removeErr = r.removeHandle(child, path.Join(rel, name))
					_ = windows.CloseHandle(child)
				}
				if err := r.keep(&kept, removeErr); err != nil {
					return err
				}
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return errors.Join(kept, err)
			}
		}
		if kept != nil {
			return kept
		}
	} else if r.Entries != nil {
		entry := r.Entries[rel]
		switch {
		case entry.Kind == "symlink" && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
			target, err := readWindowsSymlinkTarget(handle)
			if err != nil {
				return err
			}
			if entry.Target != target {
				return ErrPostcondition
			}
		case entry.Kind == "file" && info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0:
			if err := entry.verifyFile(windowsHandleTarget{handle: handle, path: rel}); err != nil {
				return err
			}
		default:
			return ErrPostcondition
		}
	}
	if r.Entries != nil && r.VerifyBeforeUnlink != nil {
		if err := r.VerifyBeforeUnlink(rel, r.Entries[rel]); err != nil {
			return err
		}
	}
	if err := r.beforeUnlink(); err != nil {
		return err
	}
	flags := uint32(windows.FILE_DISPOSITION_DELETE | windows.FILE_DISPOSITION_POSIX_SEMANTICS | windows.FILE_DISPOSITION_IGNORE_READONLY_ATTRIBUTE)
	var iosb windows.IO_STATUS_BLOCK
	err := windows.NtSetInformationFile(handle, &iosb, (*byte)(unsafe.Pointer(&flags)), uint32(unsafe.Sizeof(flags)), windows.FileDispositionInformationEx)
	if status, ok := err.(windows.NTStatus); ok {
		return status.Errno()
	}
	return err
}

func (entry TreeEntry) verifyFile(target Target) error {
	info, err := target.Lstat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != entry.Size || info.Mode().Perm() != entry.Mode {
		return ErrPostcondition
	}
	f, err := target.Open()
	if err != nil {
		return err
	}
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errors.Join(ErrPostcondition, err, f.Close())
	}
	h := sha256.New()
	n, readErr := io.Copy(h, f)
	if err := errors.Join(readErr, f.Close()); err != nil {
		return err
	}
	if n != entry.Size || hex.EncodeToString(h.Sum(nil)) != entry.SHA256 {
		return ErrPostcondition
	}
	return nil
}
