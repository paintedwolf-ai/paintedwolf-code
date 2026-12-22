package declindex

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// racilyCleanCoarseGrain bounds the kernel coarse-clock step (e.g. Linux
// CONFIG_HZ=100 10 ms jiffies with safety margin) within which an in-place
// overwrite with restored mtime can keep the exact same dev, inode, size,
// mtime, ctime, and mode.
const racilyCleanCoarseGrain = int64(20 * time.Millisecond)

func contentDigestHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// declRevisionMatches compares a stored revision_key (size:mtime:ctime:mode[:dev:ino])
// against a discovered file's RevisionKey.
func declRevisionMatches(stored string, f DiscoveredFile) bool {
	if !f.CatalogMetaOnly {
		return stored == f.RevisionKey
	}
	// Catalog entries carry (size, mtime) without ctime; stored keys are size:mtime:ctime:mode[:dev:ino].
	return strings.HasPrefix(stored, f.RevisionKey)
}

// parseRevisionChangedUnixNano extracts the metadata change timestamp (field 2,
// falling back to mtime field 1 if ctime is zero) from a structured
// FormatRevisionKey value. Synthetic keys (e.g. "rev1") return (0, false).
func parseRevisionChangedUnixNano(revKey string) (int64, bool) {
	p1 := strings.IndexByte(revKey, ':')
	if p1 <= 0 {
		return 0, false
	}
	rest := revKey[p1+1:]
	p2 := strings.IndexByte(rest, ':')
	if p2 <= 0 {
		return 0, false
	}
	mtimeStr := rest[:p2]
	rest = rest[p2+1:]
	p3 := strings.IndexByte(rest, ':')
	if p3 <= 0 {
		return 0, false
	}
	ctimeStr := rest[:p3]
	if ctime, err := strconv.ParseInt(ctimeStr, 10, 64); err == nil && ctime > 0 {
		return ctime, true
	}
	if mtime, err := strconv.ParseInt(mtimeStr, 10, 64); err == nil && mtime > 0 {
		return mtime, true
	}
	return 0, false
}

// isRacilyClean reports whether rec's file change timestamp was within one
// filesystem clock grain of the scan that recorded it, meaning an in-place
// overwrite with restored mtime could collide on dev, inode, size, mtime,
// ctime, and mode without advancing any metadata field.
func isRacilyClean(rec fileRecord) bool {
	if rec.contentHash == "" {
		return false
	}
	ts, ok := parseRevisionChangedUnixNano(rec.revisionKey)
	if !ok {
		return false
	}
	grain := racilyCleanCoarseGrain
	if ts%int64(time.Second) == 0 {
		grain = int64(time.Second)
	}
	return rec.scannedAt <= 0 || rec.scannedAt-ts < grain
}

// verifyRacilyCleanContent verifies that the live file's bytes still match the
// stored SHA-256 digest so unchanged racily-clean files are reused without
// re-parsing while same-tick in-place overwrites are caught immediately.
func verifyRacilyCleanContent(osRoot *os.Root, opener *rootFileOpener, relPath, wantHash string, maxBytes int64) bool {
	if osRoot == nil || wantHash == "" {
		return false
	}
	f, err := openRegularInRoot(osRoot, opener, filepath.FromSlash(relPath))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	data, err := readFileBounded(f, info.Size(), maxBytes)
	if err != nil || int64(len(data)) > maxBytes {
		return false
	}
	return contentDigestHex(data) == wantHash
}

// canReuseFileRecord is the single revision authority deciding whether a stored
// decl_files record can be reused for f without re-parsing.
func canReuseFileRecord(
	rec fileRecord,
	f DiscoveredFile,
	reqSeq uint64,
	parserVersion string,
	osRoot *os.Root,
	opener *rootFileOpener,
	maxBytes int64,
) bool {
	if f.RevisionKey == "" ||
		rec.parserVersion != parserVersion ||
		rec.verifiedSeq < reqSeq ||
		!declRevisionMatches(rec.revisionKey, f) {
		return false
	}
	if !isRacilyClean(rec) {
		return true
	}
	return verifyRacilyCleanContent(osRoot, opener, f.Path, rec.contentHash, maxBytes)
}
