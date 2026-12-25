//go:build windows

package sessions

import (
	"errors"
	"io/fs"
	"os"

	"golang.org/x/sys/windows"
)

// openPinnedRootHandle opens a live Windows directory handle with
// FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE so an attached root
// remains renameable and replaceable while pinned, rejecting reparse points
// and deriving the pinned fs.FileInfo identity directly from the live handle.
func openPinnedRootHandle(path string) (pinnedRootHandle, fs.FileInfo, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, nil, err
	}
	handle, err := windows.CreateFile(
		name,
		windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT,
		0,
	)
	if err != nil {
		return nil, nil, err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		_ = windows.CloseHandle(handle)
		return nil, nil, err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		_ = windows.CloseHandle(handle)
		return nil, nil, errors.New("credential root handle is not a non-reparse directory")
	}
	file := os.NewFile(uintptr(handle), path)
	if file == nil {
		_ = windows.CloseHandle(handle)
		return nil, nil, errors.New("failed to wrap pinned Windows root handle")
	}
	statInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, nil, err
	}
	return file, statInfo, nil
}
