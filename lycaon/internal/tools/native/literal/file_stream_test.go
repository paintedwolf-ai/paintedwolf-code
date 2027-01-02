package literal

import (
	"strings"
	"testing"
)

func TestFileBoundedHeaderPreservesSplitUTF8AndRejectsMalformedTail(t *testing.T) {
	// The bounded identification prefix stops partway through the final scalar.
	prefix := "é" + strings.Repeat("a", 64<<10)
	h := newHarness(t, map[string]string{
		"split":      prefix + "😀" + strings.Repeat("x", 64),
		"malformed":  prefix + "\xff" + strings.Repeat("x", 64),
		"incomplete": prefix + "\xf0\x9f",
	})
	h.exec("", "file", "-b", "split").expect(t, "bounded Unicode header", "UTF-8 Unicode text\n", "", 0)
	h.exec("", "file", "-b", "malformed").expect(t, "malformed Unicode header", "data\n", "", 0)
	h.exec("", "file", "-b", "incomplete").expect(t, "incomplete final scalar", "data\n", "", 0)
}

func TestFileMimeBOMPrintsSingleCharset(t *testing.T) {
	cases := []struct {
		name string
		file string
		body string
		want string
	}{
		{name: "utf8", file: "utf8.txt", body: "\xef\xbb\xbfhello\n", want: "text/plain; charset=utf-8\n"},
		{name: "utf16le", file: "utf16le.txt", body: "\xff\xfeh\x00i\x00\n\x00", want: "text/plain; charset=utf-16le\n"},
		{name: "utf16be", file: "utf16be.txt", body: "\xfe\xff\x00h\x00i\x00\n", want: "text/plain; charset=utf-16be\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{tc.file: tc.body})
			h.exec("", "file", "-b", "-i", tc.file).expect(t, tc.name+" bom mime", tc.want, "", 0)
		})
	}
}

func TestFileRejectsIncompleteELFAndPEHeaders(t *testing.T) {
	// 16 bytes with only the ELF magic and zeroed identification fields.
	elfMagicOnly := "\x7fELF" + strings.Repeat("\x00", 12)
	// Valid 16-byte ELF e_ident (ELF64, LSB, EV_CURRENT).
	elfValidIdent := "\x7fELF\x02\x01\x01" + strings.Repeat("\x00", 9)

	// 88-byte PE buffer with e_lfanew = 0x54 (84) and "PE\x00\x00" at offset 84,
	// cut off immediately after the signature (missing 20-byte COFF header).
	peTrunc := make([]byte, 88)
	peTrunc[0], peTrunc[1] = 'M', 'Z'
	peTrunc[0x3c] = 0x54
	copy(peTrunc[0x54:], "PE\x00\x00")

	// Valid 88-byte PE buffer with e_lfanew = 0x40 (64), "PE\x00\x00" + 20-byte COFF header.
	peValid := make([]byte, 88)
	peValid[0], peValid[1] = 'M', 'Z'
	peValid[0x3c] = 0x40
	copy(peValid[0x40:], "PE\x00\x00")

	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "elf_magic_only", body: elfMagicOnly, want: "data\n"},
		{name: "elf_valid", body: elfValidIdent, want: "ELF executable\n"},
		{name: "pe_truncated", body: string(peTrunc), want: "data\n"},
		{name: "pe_valid", body: string(peValid), want: "PE executable (validated PE offset/signature required)\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, map[string]string{tc.name: tc.body})
			h.exec("", "file", "-b", tc.name).expect(t, tc.name, tc.want, "", 0)
		})
	}
}
