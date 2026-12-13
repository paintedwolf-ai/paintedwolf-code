//go:build windows

package fseffect

import (
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/lycaon/lycaon/internal/testutil"
)

func encodeUTF16LE(s string) []byte {
	u := utf16.Encode([]rune(s))
	out := make([]byte, len(u)*2)
	for i, v := range u {
		binary.LittleEndian.PutUint16(out[i*2:], v)
	}
	return out
}

func buildSymlinkReparseBuffer(substituteName, printName string, flags uint32) []byte {
	sub := encodeUTF16LE(substituteName)
	prt := encodeUTF16LE(printName)
	pathBuf := append(append([]byte{}, sub...), prt...)
	dataLen := windowsSymlinkBodyBytes + len(pathBuf)
	buf := make([]byte, windowsReparseHeaderBytes+dataLen)
	binary.LittleEndian.PutUint32(buf[0:4], windowsReparseTagSymlink)
	binary.LittleEndian.PutUint16(buf[4:6], uint16(dataLen))
	binary.LittleEndian.PutUint16(buf[8:10], 0)
	binary.LittleEndian.PutUint16(buf[10:12], uint16(len(sub)))
	binary.LittleEndian.PutUint16(buf[12:14], uint16(len(sub)))
	binary.LittleEndian.PutUint16(buf[14:16], uint16(len(prt)))
	binary.LittleEndian.PutUint32(buf[16:20], flags)
	copy(buf[20:], pathBuf)
	return buf
}

func buildMountPointReparseBuffer(substituteName, printName string) []byte {
	sub := encodeUTF16LE(substituteName)
	prt := encodeUTF16LE(printName)
	pathBuf := append(append([]byte{}, sub...), prt...)
	dataLen := windowsMountPointBodyBytes + len(pathBuf)
	buf := make([]byte, windowsReparseHeaderBytes+dataLen)
	binary.LittleEndian.PutUint32(buf[0:4], windowsReparseTagMountPoint)
	binary.LittleEndian.PutUint16(buf[4:6], uint16(dataLen))
	binary.LittleEndian.PutUint16(buf[8:10], 0)
	binary.LittleEndian.PutUint16(buf[10:12], uint16(len(sub)))
	binary.LittleEndian.PutUint16(buf[12:14], uint16(len(sub)))
	binary.LittleEndian.PutUint16(buf[14:16], uint16(len(prt)))
	copy(buf[16:], pathBuf)
	return buf
}

func TestParseWindowsReparseTargetIgnoresDivergentPrintName(t *testing.T) {
	t.Parallel()
	buf := buildSymlinkReparseBuffer(`\??\C:\real\target.txt`, `C:\spoofed\display.txt`, 0)
	got, err := parseWindowsReparseTarget(buf)
	testutil.FailErr(t, "parseWindowsReparseTarget divergent print name", err)
	if got != `C:\real\target.txt` {
		t.Fatalf("got = %q, want %q (must bind to SubstituteName, never PrintName)", got, `C:\real\target.txt`)
	}

	relBuf := buildSymlinkReparseBuffer(`..\real.txt`, `innocent.txt`, windowsSymlinkFlagRelative)
	gotRel, err := parseWindowsReparseTarget(relBuf)
	testutil.FailErr(t, "parseWindowsReparseTarget relative divergent print name", err)
	if gotRel != `..\real.txt` {
		t.Fatalf("got relative = %q, want %q", gotRel, `..\real.txt`)
	}
}

func TestParseWindowsReparseTargetNormalization(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		buf  []byte
		want string
	}{
		{
			name: "relative symlink",
			buf:  buildSymlinkReparseBuffer(`sub\target.txt`, `sub\target.txt`, windowsSymlinkFlagRelative),
			want: `sub\target.txt`,
		},
		{
			name: "absolute drive letter symlink",
			buf:  buildSymlinkReparseBuffer(`\??\C:\workspace\file.txt`, `C:\workspace\file.txt`, 0),
			want: `C:\workspace\file.txt`,
		},
		{
			name: "UNC symlink",
			buf:  buildSymlinkReparseBuffer(`\??\UNC\server\share\dir\file.txt`, `\\server\share\dir\file.txt`, 0),
			want: `\\server\share\dir\file.txt`,
		},
		{
			name: "volume GUID symlink",
			buf:  buildSymlinkReparseBuffer(`\??\Volume{1234}\foo`, `C:\foo`, 0),
			want: `\\?\Volume{1234}\foo`,
		},
		{
			name: "mount point junction",
			buf:  buildMountPointReparseBuffer(`\??\D:\mounted\dir`, `D:\spoofed`),
			want: `D:\mounted\dir`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseWindowsReparseTarget(tc.buf)
			testutil.FailErr(t, "parseWindowsReparseTarget", err)
			if got != tc.want {
				t.Fatalf("got = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseWindowsReparseTargetRejectsMalformedBuffers(t *testing.T) {
	t.Parallel()
	valid := buildSymlinkReparseBuffer(`target.txt`, `target.txt`, windowsSymlinkFlagRelative)

	oddOffset := append([]byte{}, valid...)
	binary.LittleEndian.PutUint16(oddOffset[8:10], 1)

	oddLen := append([]byte{}, valid...)
	binary.LittleEndian.PutUint16(oddLen[10:12], 3)

	oobLen := append([]byte{}, valid...)
	binary.LittleEndian.PutUint16(oobLen[10:12], 0xFFFE)

	oobDataLen := append([]byte{}, valid...)
	binary.LittleEndian.PutUint16(oobDataLen[4:6], 0xFFFF)

	unknownTag := append([]byte{}, valid...)
	binary.LittleEndian.PutUint32(unknownTag[0:4], 0x80000013)

	cases := []struct {
		name string
		buf  []byte
	}{
		{name: "short header", buf: valid[:4]},
		{name: "short symlink body", buf: valid[:16]},
		{name: "data length exceeds buffer", buf: oobDataLen},
		{name: "odd substitute offset", buf: oddOffset},
		{name: "odd substitute length", buf: oddLen},
		{name: "out-of-bounds substitute length", buf: oobLen},
		{name: "unknown reparse tag", buf: unknownTag},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, err := parseWindowsReparseTarget(tc.buf); err == nil {
				t.Fatalf("expected error, got %q", got)
			} else if !strings.Contains(err.Error(), "symbolic link changed before removal") {
				t.Fatalf("err = %v, want symbolic link changed conflict", err)
			}
		})
	}
}
