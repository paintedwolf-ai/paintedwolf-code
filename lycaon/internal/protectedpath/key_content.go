package protectedpath

import (
	"io"
	"os"
	"strings"
)

// keyFileBytes is above any certificate bundle in use.
const keyFileBytes = 4 << 20

// HoldsPrivateKey reports whether text contains a private key block, or its end.
func HoldsPrivateKey(text string) bool {
	return strings.Contains(text, "PRIVATE KEY-----") || strings.Contains(text, "PRIVATE KEY BLOCK-----")
}

// OnlyPublicBlocks reports text made of certificates, public keys or
// parameters. Text without any block says nothing and does not count.
func OnlyPublicBlocks(text string) bool {
	return strings.Contains(text, "-----BEGIN ") && !HoldsPrivateKey(text)
}

// StoresPrivateKey reports a private key saved in the file, whatever its name says.
func StoresPrivateKey(path string) bool {
	text, _ := readKeyFile(path)
	return HoldsPrivateKey(text)
}

// StoresOnlyPublicBlocks reports a file named like a key that was read to its
// end and holds none.
func StoresOnlyPublicBlocks(path string) bool {
	text, whole := readKeyFile(path)
	return whole && OnlyPublicBlocks(text)
}

func isFolder(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func readKeyFile(path string) (text string, whole bool) {
	// Opening a pipe would wait for its writer.
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	file, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	raw, err := io.ReadAll(io.LimitReader(file, keyFileBytes+1))
	return string(raw), err == nil && len(raw) <= keyFileBytes
}
