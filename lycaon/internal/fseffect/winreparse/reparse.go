// Package winreparse decodes Windows REPARSE_DATA_BUFFER payloads for symbolic
// link and mount point targets using SubstituteName only (matching Go's
// os.Readlink / os.normaliseLinkPath semantics).
package winreparse

import (
	"encoding/binary"
	"fmt"
	"unicode/utf16"
)

const (
	// MaxBufferBytes is the maximum size of a Windows REPARSE_DATA_BUFFER.
	MaxBufferBytes = 16 * 1024

	tagSymlink    uint32 = 0xA000000C
	tagMountPoint uint32 = 0xA0000003
	flagRelative  uint32 = 0x00000001

	headerBytes    = 8
	symlinkBody    = 12
	mountPointBody = 8
)

// ParseTarget extracts the kernel-resolved target path from a raw Windows
// REPARSE_DATA_BUFFER using SubstituteName only. PrintName is display text and
// is never trusted.
func ParseTarget(buf []byte) (string, error) {
	if len(buf) < headerBytes {
		return "", fmt.Errorf("symbolic link changed before removal")
	}
	tag := binary.LittleEndian.Uint32(buf[0:4])
	dataLen := int(binary.LittleEndian.Uint16(buf[4:6]))
	dataEnd := headerBytes + dataLen
	if dataEnd > len(buf) {
		return "", fmt.Errorf("symbolic link changed before removal")
	}

	switch tag {
	case tagSymlink:
		pathStart := headerBytes + symlinkBody
		if dataEnd < pathStart {
			return "", fmt.Errorf("symbolic link changed before removal")
		}
		subOff := int(binary.LittleEndian.Uint16(buf[8:10]))
		subLen := int(binary.LittleEndian.Uint16(buf[10:12]))
		flags := binary.LittleEndian.Uint32(buf[16:20])
		target, err := decodeUTF16(buf[pathStart:dataEnd], subOff, subLen)
		if err != nil {
			return "", err
		}
		if flags&flagRelative != 0 {
			return target, nil
		}
		return normalizeLinkPath(target), nil

	case tagMountPoint:
		pathStart := headerBytes + mountPointBody
		if dataEnd < pathStart {
			return "", fmt.Errorf("symbolic link changed before removal")
		}
		subOff := int(binary.LittleEndian.Uint16(buf[8:10]))
		subLen := int(binary.LittleEndian.Uint16(buf[10:12]))
		target, err := decodeUTF16(buf[pathStart:dataEnd], subOff, subLen)
		if err != nil {
			return "", err
		}
		return normalizeLinkPath(target), nil

	default:
		return "", fmt.Errorf("symbolic link changed before removal")
	}
}

func decodeUTF16(pathBuf []byte, offset, length int) (string, error) {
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

// normalizeLinkPath mirrors Go's os.normaliseLinkPath for absolute reparse
// targets:
//   - \??\C:\foo\bar       -> C:\foo\bar
//   - \??\UNC\server\share -> \\server\share
//   - \??\Volume{abc}\     -> \\?\Volume{abc}\
func normalizeLinkPath(path string) string {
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
