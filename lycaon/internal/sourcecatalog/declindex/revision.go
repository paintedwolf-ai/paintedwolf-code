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

// clockTrust scopes filesystem kernel-clock trust to the actual file or mount.
// Files on the same device as rootPath reuse rootSharesClock with zero extra
// syscalls; files on a different device (nested mount) probe sharesKernelClock
// on the file's path; missing device identity fails closed.
type clockTrust struct {
	rootPath          string
	rootDev           uint64
	rootDevOK         bool
	rootSharesClock   bool
	sharesKernelClock func(path string) bool
	observeClock      func() (time.Time, bool)
}

func newClockTrust(osRoot *os.Root, rootPath string, sharesKernelClock func(string) bool, observeClock func() (time.Time, bool)) clockTrust {
	ct := clockTrust{
		rootPath:          rootPath,
		sharesKernelClock: sharesKernelClock,
		observeClock:      observeClock,
	}
	if sharesKernelClock != nil && rootPath != "" {
		ct.rootSharesClock = sharesKernelClock(rootPath)
	}
	if osRoot != nil {
		if info, err := osRoot.Stat("."); err == nil {
			ct.rootDev, ct.rootDevOK = fileDeviceID(info)
		}
	}
	return ct
}

func (ct clockTrust) observe() (int64, bool) {
	if ct.observeClock == nil {
		return 0, false
	}
	ts, ok := ct.observeClock()
	if !ok {
		return 0, false
	}
	ns := ts.UnixNano()
	return ns, ns > 0
}

func (ct clockTrust) sharesClockForDevice(dev uint64, devOK bool, relPath string) bool {
	if !devOK || !ct.rootDevOK {
		return false
	}
	if dev == ct.rootDev {
		return ct.rootSharesClock
	}
	if ct.sharesKernelClock == nil || ct.rootPath == "" || relPath == "" {
		return false
	}
	return ct.sharesKernelClock(filepath.Join(ct.rootPath, filepath.FromSlash(relPath)))
}

func (ct clockTrust) sharesClockForRecord(rec fileRecord, relPath string) bool {
	dev, ok := parseRevisionDev(rec.revisionKey)
	return ct.sharesClockForDevice(dev, ok, relPath)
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

// parseRevisionDev extracts the hex device ID (field 4) from a structured
// FormatRevisionKey value (size:mtime:ctime:mode:dev:ino).
func parseRevisionDev(revKey string) (uint64, bool) {
	rest := revKey
	for range 4 {
		idx := strings.IndexByte(rest, ':')
		if idx < 0 {
			return 0, false
		}
		rest = rest[idx+1:]
	}
	idx := strings.IndexByte(rest, ':')
	if idx <= 0 {
		return 0, false
	}
	dev, err := strconv.ParseUint(rest[:idx], 16, 64)
	if err != nil {
		return 0, false
	}
	return dev, true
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
// unchanged records can be settled once a trusted kernel clock has advanced
// past their stamp without risking false settlement on a concurrent same-tick
// write or an unavailable clock observation.
func verifyRacilyCleanContent(
	osRoot *os.Root,
	opener *rootFileOpener,
	relPath string,
	rec fileRecord,
	catalogMetaOnly bool,
	trust clockTrust,
	stampOf func(os.FileInfo) FileStamp,
	maxBytes int64,
) (matched bool, verified bool, settledAt int64) {
	if osRoot == nil || rec.contentHash == "" {
		return false, false, 0
	}
	verifyObservedAt, clockOK := trust.observe()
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
	if clockOK && stampOf != nil && FormatRevisionKey(info, stampOf(info)) == rec.revisionKey {
		liveDev, liveDevOK := fileDeviceID(info)
		liveSharesClock := trust.sharesClockForDevice(liveDev, liveDevOK, relPath)
		if liveSharesClock && !isRacilyCleanAt(rec.revisionKey, verifyObservedAt, catalogMetaOnly, liveSharesClock) {
			settledAt = verifyObservedAt
		}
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
	trust clockTrust,
	stampOf func(os.FileInfo) FileStamp,
	maxBytes int64,
) reuseOutcome {
	if f.RevisionKey == "" ||
		rec.parserVersion != parserVersion ||
		rec.verifiedSeq < reqSeq ||
		!declRevisionMatches(rec.revisionKey, f) {
		return reuseOutcome{}
	}
	sharesClock := trust.sharesClockForRecord(rec, f.Path)
	if !isRacilyClean(rec, f.CatalogMetaOnly, sharesClock) {
		return reuseOutcome{reused: true}
	}
	matched, verified, settledAt := verifyRacilyCleanContent(
		osRoot, opener, f.Path, rec, f.CatalogMetaOnly, trust, stampOf, maxBytes,
	)
	return reuseOutcome{reused: matched, verified: verified, settledAt: settledAt}
}
