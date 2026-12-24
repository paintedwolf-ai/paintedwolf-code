package declindex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
)

func contentSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// boundedWorkers is the file concurrency for one lookup. Background warming
// stays on one goroutine.
func boundedWorkers(background bool) int {
	if background {
		return 1
	}
	return min(max(runtime.GOMAXPROCS(0), 1), 16)
}

// persistedRows verifies stored rows against live files.
type persistedRows struct {
	osRoot   *os.Root
	opener   *rootFileOpener
	stampOf  func(os.FileInfo) FileStamp
	floorOf  func(*os.File) ChangeFloor
	maxBytes int64
	// keepFailures also accepts a stored failure to read or analyze a file that
	// has not changed. A lookup that scans tries such a file again instead.
	keepFailures bool
}

// verdict is the outcome of checking one stored row. settles marks a
// provisional row whose digest matched when later changes must show in its key.
type verdict struct {
	reuse   bool
	settles bool
}

// check decides whether rec still describes f. A settled row needs only
// matching metadata; a provisional row also needs a matching digest. Any error
// or mismatch returns no reuse, so the caller scans the file again.
func (p persistedRows) check(f DiscoveredFile, rec fileRecord) verdict {
	if rec.revisionKey == "" {
		return verdict{}
	}
	if rec.contentSHA256 == "" {
		unchanged := f.RevisionKey == rec.revisionKey || f.CatalogMetaOnly && strings.HasPrefix(rec.revisionKey, f.RevisionKey)
		return verdict{reuse: p.keepFailures && rec.state == DeclarationStateError && unchanged}
	}
	// This lookup reads files that an earlier one found too large.
	if rec.state == DeclarationStateOversized && f.Size <= p.maxBytes {
		return verdict{}
	}
	if f.CatalogMetaOnly {
		if !strings.HasPrefix(rec.revisionKey, f.RevisionKey) {
			return verdict{}
		}
	} else {
		if rec.revisionKey != f.RevisionKey {
			return verdict{}
		}
		if rec.settled {
			return verdict{reuse: true}
		}
	}
	fsPath := filepath.FromSlash(f.Path)
	lstatInfo, err := lstatInRoot(p.osRoot, p.opener, fsPath)
	if err != nil || !lstatInfo.Mode().IsRegular() ||
		FormatRevisionKey(lstatInfo, p.stampOf(lstatInfo)) != rec.revisionKey {
		return verdict{}
	}
	if rec.settled {
		return verdict{reuse: true}
	}
	return p.checkDigest(fsPath, lstatInfo, rec)
}

func (p persistedRows) checkDigest(fsPath string, lstatInfo os.FileInfo, rec fileRecord) verdict {
	file, err := openRegularInRoot(p.osRoot, p.opener, fsPath)
	if err != nil {
		return verdict{}
	}
	defer func() { _ = file.Close() }()
	floor := p.floorOf(file)
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || !sameRootFile(lstatInfo, openedInfo) {
		return verdict{}
	}
	if FormatRevisionKey(openedInfo, p.stampOf(openedInfo)) != rec.revisionKey {
		return verdict{}
	}
	data, err := readFileBounded(file, openedInfo.Size(), p.maxBytes)
	if err != nil || contentSHA256Hex(data) != rec.contentSHA256 {
		return verdict{}
	}
	return verdict{reuse: true, settles: floor.Settles(fspath.ObserveFile(openedInfo))}
}

// checkAll checks files[i] against recs[i] with bounded concurrency, stopping
// between files once ctx ends.
func (p persistedRows) checkAll(ctx context.Context, files []DiscoveredFile, recs []fileRecord, workers int) ([]verdict, error) {
	out := make([]verdict, len(files))
	eachIndex(ctx, len(files), workers, func(i int) { out[i] = p.check(files[i], recs[i]) })
	return out, ctx.Err()
}

// eachIndex calls work for 0 to count-1 with bounded concurrency. It starts no
// further call once ctx ends.
func eachIndex(ctx context.Context, count, workers int, work func(i int)) {
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(workers, count) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= count {
					return
				}
				work(i)
			}
		})
	}
	wg.Wait()
}
