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

type settledScan struct {
	path        string
	writeGen    uint64
	revisionKey string
	scannedAt   int64
}

type reuseOutcome struct {
	reused    bool
	verified  bool
	settledAt int64
}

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

// parseRevisionTimesUnixNano extracts mtime (field 1) and ctime (field 2) from
// a structured FormatRevisionKey value (size:mtime:ctime:mode[:dev:ino]).
func parseRevisionTimesUnixNano(revKey string) (mtime int64, ctime int64, ok bool) {
	p1 := strings.IndexByte(revKey, ':')
	if p1 <= 0 {
		return 0, 0, false
	}
	rest := revKey[p1+1:]
	p2 := strings.IndexByte(rest, ':')
	if p2 <= 0 {
		return 0, 0, false
	}
	mtimeStr := rest[:p2]
	rest = rest[p2+1:]
	p3 := strings.IndexByte(rest, ':')
	if p3 <= 0 {
		return 0, 0, false
	}
	ctimeStr := rest[:p3]
	mVal, err := strconv.ParseInt(mtimeStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	cVal, err := strconv.ParseInt(ctimeStr, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	return mVal, cVal, true
}

// racyReference aligns observed to stamp's resolution: a whole-second stamp
// compares against the observed second so a later edit in that same second
// still counts as racily clean.
func racyReference(stamp, observed int64) int64 {
	if stamp%int64(time.Second) == 0 {
		return (observed / int64(time.Second)) * int64(time.Second)
	}
	return observed
}

// isRacilyCleanAt reports whether a revision key observed at observedAt lacks
// a trustworthy proof that no same-tick edit could collide on its metadata.
// Ambiguous evidence (untrusted filesystem clock, missing ctime, missing
// observation time, or same-tick/whole-second overlap) always fails closed.
func isRacilyCleanAt(revKey string, observedAt int64, catalogMetaOnly, sharesKernelClock bool) bool {
	if !sharesKernelClock || observedAt <= 0 {
		return true
	}
	mtime, ctime, ok := parseRevisionTimesUnixNano(revKey)
	if !ok || ctime <= 0 {
		return true
	}
	if ctime >= racyReference(ctime, observedAt) {
		return true
	}
	if catalogMetaOnly && (mtime <= 0 || mtime >= racyReference(mtime, observedAt)) {
		return true
	}
	return false
}

// isRacilyClean reports whether rec requires content verification before reuse.
func isRacilyClean(rec fileRecord, catalogMetaOnly, sharesKernelClock bool) bool {
	return isRacilyCleanAt(rec.revisionKey, rec.scannedAt, catalogMetaOnly, sharesKernelClock)
}

// verifyRacilyCleanContent verifies that the live file's bytes still match the
// stored SHA-256 digest. It captures verifyObservedAt before opening/reading so
// unchanged records can be settled once the kernel clock has advanced past
// their stamp without risking false settlement on a concurrent same-tick write.
func verifyRacilyCleanContent(
	osRoot *os.Root,
	opener *rootFileOpener,
	relPath string,
	rec fileRecord,
	catalogMetaOnly bool,
	sharesKernelClock bool,
	stampOf func(os.FileInfo) FileStamp,
	now func() time.Time,
	maxBytes int64,
) (matched bool, verified bool, settledAt int64) {
	if osRoot == nil || rec.contentHash == "" {
		return false, false, 0
	}
	verifyObservedAt := now().UnixNano()
	f, err := openRegularInRoot(osRoot, opener, filepath.FromSlash(relPath))
	if err != nil {
		return false, false, 0
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return false, true, 0
	}
	data, err := readFileBounded(f, info.Size(), maxBytes)
	if err != nil || int64(len(data)) > maxBytes {
		return false, true, 0
	}
	if contentDigestHex(data) != rec.contentHash {
		return false, true, 0
	}
	if sharesKernelClock && stampOf != nil &&
		FormatRevisionKey(info, stampOf(info)) == rec.revisionKey &&
		!isRacilyCleanAt(rec.revisionKey, verifyObservedAt, catalogMetaOnly, sharesKernelClock) {
		settledAt = verifyObservedAt
	}
	return true, true, settledAt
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
	sharesKernelClock bool,
	stampOf func(os.FileInfo) FileStamp,
	now func() time.Time,
	maxBytes int64,
) reuseOutcome {
	if f.RevisionKey == "" ||
		rec.parserVersion != parserVersion ||
		rec.verifiedSeq < reqSeq ||
		!declRevisionMatches(rec.revisionKey, f) {
		return reuseOutcome{}
	}
	if !isRacilyClean(rec, f.CatalogMetaOnly, sharesKernelClock) {
		return reuseOutcome{reused: true}
	}
	matched, verified, settledAt := verifyRacilyCleanContent(
		osRoot, opener, f.Path, rec, f.CatalogMetaOnly, sharesKernelClock, stampOf, now, maxBytes,
	)
	return reuseOutcome{reused: matched, verified: verified, settledAt: settledAt}
}
