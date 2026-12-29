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
	h := newHarness(t, map[string]string{
		"utf8.txt":    "\xef\xbb\xbfhello\n",
		"utf16le.txt": "\xff\xfeh\x00i\x00\n\x00",
		"utf16be.txt": "\xfe\xff\x00h\x00i\x00\n",
	})
	h.exec("", "file", "-b", "-i", "utf8.txt").expect(t, "utf8 bom mime", "text/plain; charset=utf-8\n", "", 0)
	h.exec("", "file", "-b", "-i", "utf16le.txt").expect(t, "utf16le bom mime", "text/plain; charset=utf-16le\n", "", 0)
	h.exec("", "file", "-b", "-i", "utf16be.txt").expect(t, "utf16be bom mime", "text/plain; charset=utf-16be\n", "", 0)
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

	h := newHarness(t, map[string]string{
		"elf_magic_only": elfMagicOnly,
		"elf_valid":      elfValidIdent,
		"pe_truncated":   string(peTrunc),
		"pe_valid":       string(peValid),
	})
	h.exec("", "file", "-b", "elf_magic_only").expect(t, "elf magic only", "data\n", "", 0)
	h.exec("", "file", "-b", "elf_valid").expect(t, "elf valid ident", "ELF executable\n", "", 0)
	h.exec("", "file", "-b", "pe_truncated").expect(t, "pe cut off after signature", "data\n", "", 0)
	h.exec("", "file", "-b", "pe_valid").expect(t, "pe with coff header", "PE executable (validated PE offset/signature required)\n", "", 0)
}
