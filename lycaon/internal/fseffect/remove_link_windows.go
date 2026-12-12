//go:build windows

package fseffect

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	windowsSymlinkFlagRelative = 0x00000001
	windowsMaxReparseBuffer    = 16 * 1024
)

type windowsReparseDataHeader struct {
	ReparseTag        uint32
	ReparseDataLength uint16
	Reserved          uint16
}

type windowsSymlinkReparseBuffer struct {
	SubstituteNameOffset uint16
	SubstituteNameLength uint16
	PrintNameOffset      uint16
	PrintNameLength      uint16
	Flags                uint32
}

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
		return err
	}
	return windows.FlushFileBuffers(parent.handle)
}

func readWindowsSymlinkTarget(handle windows.Handle) (string, error) {
	buf := make([]byte, windowsMaxReparseBuffer)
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
	headerSize := uint32(unsafe.Sizeof(windowsReparseDataHeader{}))
	bodySize := uint32(unsafe.Sizeof(windowsSymlinkReparseBuffer{}))
	if returned < headerSize+bodySize {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	header := (*windowsReparseDataHeader)(unsafe.Pointer(&buf[0]))
	if header.ReparseTag != windows.IO_REPARSE_TAG_SYMLINK {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	sym := (*windowsSymlinkReparseBuffer)(unsafe.Pointer(&buf[headerSize]))
	pathStart := headerSize + bodySize
	if sym.PrintNameLength > 0 {
		return decodeWindowsReparsePath(buf, returned, pathStart, sym.PrintNameOffset, sym.PrintNameLength)
	}
	s, err := decodeWindowsReparsePath(buf, returned, pathStart, sym.SubstituteNameOffset, sym.SubstituteNameLength)
	if err != nil {
		return "", err
	}
	if sym.Flags&windowsSymlinkFlagRelative == 0 {
		s = strings.TrimPrefix(s, `\??\`)
	}
	return s, nil
}

func decodeWindowsReparsePath(buf []byte, returned, pathStart uint32, offset, length uint16) (string, error) {
	start := pathStart + uint32(offset)
	end := start + uint32(length)
	if end > returned || length%2 != 0 {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	u16 := unsafe.Slice((*uint16)(unsafe.Pointer(&buf[start])), length/2)
	return windows.UTF16ToString(u16), nil
}
