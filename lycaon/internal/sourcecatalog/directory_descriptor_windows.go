//go:build windows

package sourcecatalog

import (
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"golang.org/x/sys/windows"
)

func openDirectoryFile(root *os.Root, name string) (*os.File, error) {
	return declindex.OpenDirectory(root, name)
}

func structuralScanDirectoryCacheSupported() bool { return false }

func openStructuralScanCacheRootFile(*os.Root) (*os.File, error) {
	return nil, errStructuralScanDirectoryCacheUnsupported
}

func duplicateStructuralScanDirectoryFile(file *os.File) (*os.File, error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	var duplicate windows.Handle
	var duplicateErr error
	if err := conn.Control(func(original uintptr) {
		process := windows.CurrentProcess()
		duplicateErr = windows.DuplicateHandle(process, windows.Handle(original), process, &duplicate, 0, false, windows.DUPLICATE_SAME_ACCESS)
	}); err != nil {
		return nil, err
	}
	if duplicateErr != nil {
		return nil, duplicateErr
	}
	return os.NewFile(uintptr(duplicate), file.Name()), nil
}

func openStructuralScanChildDirectoryFile(*os.File, string) (*os.File, error) {
	return nil, errStructuralScanDirectoryCacheUnsupported
}

func structuralScanPathMatchesOpenDirectory(*os.File, string, *os.File) (bool, error) {
	return false, errStructuralScanDirectoryCacheUnsupported
}

func normalizeStructuralScanDirectoryOpenError(err error) error { return err }

func directoryKinds(file *os.File) (*directoryKindReader, error) {
	duplicate, err := duplicateStructuralScanDirectoryFile(file)
	if err != nil {
		return nil, err
	}
	return &directoryKindReader{file: duplicate}, nil
}

// Windows keeps no change time; the creation time tells a recreated directory
// from the one whose listing was recorded.
func directoryStampOf(info os.FileInfo) DirectoryStamp {
	stamp := DirectoryStamp{Modified: info.ModTime().UnixNano()}
	if attributes, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		stamp.Changed = attributes.CreationTime.Nanoseconds()
	}
	return stamp
}

func fileStampOf(info os.FileInfo) declindex.FileStamp {
	stamp := directoryStampOf(info)
	return declindex.FileStamp{Modified: stamp.Modified, Changed: stamp.Changed}
}
