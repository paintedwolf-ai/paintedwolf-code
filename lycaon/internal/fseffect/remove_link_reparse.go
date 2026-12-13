//go:build windows

package fseffect

import (
	"encoding/binary"
	"fmt"
	"unicode/utf16"
)

const (
	windowsReparseTagSymlink    uint32 = 0xA000000C
	windowsReparseTagMountPoint uint32 = 0xA0000003
	windowsSymlinkFlagRelative  uint32 = 0x00000001

	windowsReparseHeaderBytes    = 8
	windowsSymlinkBodyBytes      = 12
	windowsMountPointBodyBytes   = 8
	windowsMaxReparseBufferBytes = 16 * 1024
)

// parseWindowsReparseTarget extracts the kernel-resolved target path from a
// raw Windows REPARSE_DATA_BUFFER using SubstituteName only (matching Go's
// os.Readlink / internal/syscall/windows SymbolicLinkReparseBuffer.Path and
// os.normaliseLinkPath). PrintName is display text and is never trusted.
func parseWindowsReparseTarget(buf []byte) (string, error) {
	if len(buf) < windowsReparseHeaderBytes {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	tag := binary.LittleEndian.Uint32(buf[0:4])
	dataLen := int(binary.LittleEndian.Uint16(buf[4:6]))
	dataEnd := windowsReparseHeaderBytes + dataLen
	if dataEnd > len(buf) {
		return "", fmt.Errorf("symbolic link changed before removal")
	}

	switch tag {
	case windowsReparseTagSymlink:
		pathStart := windowsReparseHeaderBytes + windowsSymlinkBodyBytes
		if dataEnd < pathStart {
			return "", fmt.Errorf("symbolic link changed before removal")
		}
		subOff := int(binary.LittleEndian.Uint16(buf[8:10]))
		subLen := int(binary.LittleEndian.Uint16(buf[10:12]))
		flags := binary.LittleEndian.Uint32(buf[16:20])
		target, err := decodeWindowsReparseUTF16(buf[pathStart:dataEnd], subOff, subLen)
		if err != nil {
			return "", err
		}
		if flags&windowsSymlinkFlagRelative != 0 {
			return target, nil
		}
		return normalizeWindowsLinkPath(target), nil

	case windowsReparseTagMountPoint:
		pathStart := windowsReparseHeaderBytes + windowsMountPointBodyBytes
		if dataEnd < pathStart {
			return "", fmt.Errorf("symbolic link changed before removal")
		}
		subOff := int(binary.LittleEndian.Uint16(buf[8:10]))
		subLen := int(binary.LittleEndian.Uint16(buf[10:12]))
		target, err := decodeWindowsReparseUTF16(buf[pathStart:dataEnd], subOff, subLen)
		if err != nil {
			return "", err
		}
		return normalizeWindowsLinkPath(target), nil

	default:
		return "", fmt.Errorf("symbolic link changed before removal")
	}
}

func decodeWindowsReparseUTF16(pathBuf []byte, offset, length int) (string, error) {
	if offset < 0 || length < 0 || offset%2 != 0 || length%2 != 0 {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	if offset > len(pathBuf) || length > len(pathBuf)-offset {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	raw := pathBuf[offset : offset+length]
	u16 := make([]uint16, 0, len(raw)/2)
	for i := 0; i < len(raw); i += 2 {
		v := binary.LittleEndian.Uint16(raw[i : i+2])
		if v == 0 {
			break
		}
		u16 = append(u16, v)
	}
	return string(utf16.Decode(u16)), nil
}

// normalizeWindowsLinkPath mirrors Go's os.normaliseLinkPath for absolute
// reparse targets:
//   - \??\C:\foo\bar       -> C:\foo\bar
//   - \??\UNC\server\share -> \\server\share
//   - \??\Volume{abc}\     -> \\?\Volume{abc}\
func normalizeWindowsLinkPath(path string) string {
	if len(path) < 4 || path[:4] != `\??\` {
		return path
	}
	s := path[4:]
	switch {
	case len(s) >= 2 && s[1] == ':':
		return s
	case len(s) >= 4 && s[:4] == `UNC\`:
		return `\\` + s[4:]
	default:
		return `\\?\` + s
	}
}
