//go:build windows

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/lycaon/lycaon/internal/fseffect/winreparse"
	"golang.org/x/sys/windows"
)

func removeWindowsLinkConditionally(parent *windowsParent, wantSHA string) error {
	handle, err := ntOpenLeaf(parent.handle, parent.name, windows.DELETE|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		_ = windows.CloseHandle(handle)
		return err
	}
	if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 {
		_ = windows.CloseHandle(handle)
		return fmt.Errorf("symbolic link changed before removal")
	}
	target, err := readWindowsSymlinkTarget(handle)
	if err != nil {
		_ = windows.CloseHandle(handle)
		return err
	}
	digest := sha256.Sum256([]byte(target))
	if hex.EncodeToString(digest[:]) != wantSHA {
		_ = windows.CloseHandle(handle)
		return fmt.Errorf("symbolic link changed before removal")
	}
	if err := deleteWindowsHandle(handle); err != nil {
		_ = windows.CloseHandle(handle)
		return err
	}
	if err := windows.CloseHandle(handle); err != nil {
		return WithOutcome(PerhapsMade, err)
	}
	return WithOutcome(Made, windows.FlushFileBuffers(parent.handle))
}

func readWindowsSymlinkTarget(handle windows.Handle) (string, error) {
	buf := make([]byte, winreparse.MaxBufferBytes)
	var returned uint32
	if err := windows.DeviceIoControl(
		handle,
		windows.FSCTL_GET_REPARSE_POINT,
		nil, 0,
		&buf[0], uint32(len(buf)),
		&returned,
		nil,
	); err != nil {
		return "", err
	}
	if int(returned) > len(buf) {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	return winreparse.ParseTarget(buf[:returned])
}
