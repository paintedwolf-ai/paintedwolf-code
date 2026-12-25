package workspace

import (
	"golang.org/x/sys/windows"
	"os"
)

func privateFile(path string, info os.FileInfo) bool {
	if !info.Mode().IsRegular() {
		return false
	}
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	var found windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(h, &found) == nil && found.NumberOfLinks == 1 && found.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0
}
