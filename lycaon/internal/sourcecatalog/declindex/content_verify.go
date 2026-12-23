package declindex

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
)

func contentSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// fileMatchesPersistedDigest opens relPath within osRoot without following
// symlinks, verifies its live regular-file metadata against expectedRevKey,
// reads at most maxBytes, and compares the SHA-256 digest against
// expectedSHA256. Any error, metadata mismatch, oversize file, or digest
// mismatch returns false so the caller revalidates or fails closed.
func fileMatchesPersistedDigest(
	osRoot *os.Root,
	opener *rootFileOpener,
	relPath string,
	expectedRevKey string,
	expectedSHA256 string,
	stampOf func(os.FileInfo) FileStamp,
	maxBytes int64,
) bool {
	if expectedSHA256 == "" || expectedRevKey == "" {
		return false
	}
	fsPath := filepath.FromSlash(relPath)
	lstatInfo, err := lstatInRoot(osRoot, opener, fsPath)
	if err != nil || lstatInfo.Mode()&os.ModeSymlink != 0 || !lstatInfo.Mode().IsRegular() {
		return false
	}
	if FormatRevisionKey(lstatInfo, stampOf(lstatInfo)) != expectedRevKey {
		return false
	}
	file, err := openRegularInRoot(osRoot, opener, fsPath)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || !sameRootFile(lstatInfo, openedInfo) {
		return false
	}
	if FormatRevisionKey(openedInfo, stampOf(openedInfo)) != expectedRevKey {
		return false
	}
	data, err := readFileBounded(file, openedInfo.Size(), maxBytes)
	if err != nil || int64(len(data)) > maxBytes {
		return false
	}
	return contentSHA256Hex(data) == expectedSHA256
}
