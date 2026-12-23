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
	"time"
)

// settleMargin is how much older than a read a file's ctime must be before an
// unchanged revision key alone proves unchanged bytes. Until then the stored row
// is provisional and its digest is compared again.
//
// A clock step would cover ordinary writes that share a coarse ctime. A program
// writing through a memory map moves ctime only on its first store to a page,
// and again only after Linux writes that page back, 30 seconds later by default.
// macOS moves ctime when the program flushes its mapped writes, however long that
// takes, so rows there can be old until it does.
const settleMargin = 60 * time.Second

// settledAt reports whether bytes read at readAt can be trusted by revision key
// alone. A missing ctime, or one in the future of the read, never settles.
func settledAt(stamp FileStamp, readAt time.Time) bool {
	return stamp.Changed != 0 && stamp.Changed <= readAt.Add(-settleMargin).UnixNano()
}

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
	now      func() time.Time
	maxBytes int64
}

// verdict is the outcome of checking one stored row. settles marks a
// provisional row whose digest matched after its margin had passed.
type verdict struct {
	reuse   bool
	settles bool
}

// check decides whether rec still describes f. A settled row needs only
// matching metadata; a provisional row also needs a matching digest. Any error
// or mismatch returns no reuse, so the caller scans the file again.
func (p persistedRows) check(f DiscoveredFile, rec fileRecord) verdict {
	if rec.contentSHA256 == "" || rec.revisionKey == "" {
		return verdict{}
	}
	// The stored outcome must suit this lookup's byte limit.
	if (f.Size > p.maxBytes) != (rec.state == DeclarationStateOversized) {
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
		if f.ContentSHA256 != "" {
			return verdict{reuse: rec.contentSHA256 == f.ContentSHA256}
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
	readAt := p.now()
	file, err := openRegularInRoot(p.osRoot, p.opener, fsPath)
	if err != nil {
		return verdict{}
	}
	defer func() { _ = file.Close() }()
	openedInfo, err := file.Stat()
	if err != nil || !openedInfo.Mode().IsRegular() || !sameRootFile(lstatInfo, openedInfo) {
		return verdict{}
	}
	stamp := p.stampOf(openedInfo)
	if FormatRevisionKey(openedInfo, stamp) != rec.revisionKey {
		return verdict{}
	}
	data, err := readFileBounded(file, openedInfo.Size(), p.maxBytes)
	if err != nil || contentSHA256Hex(data) != rec.contentSHA256 {
		return verdict{}
	}
	return verdict{reuse: true, settles: settledAt(stamp, readAt)}
}

// checkAll checks files[i] against recs[i] with bounded concurrency, stopping
// between files once ctx ends.
func (p persistedRows) checkAll(ctx context.Context, files []DiscoveredFile, recs []fileRecord, workers int) ([]verdict, error) {
	out := make([]verdict, len(files))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(workers, len(files)) {
		wg.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(files) {
					return
				}
				out[i] = p.check(files[i], recs[i])
			}
		})
	}
	wg.Wait()
	return out, ctx.Err()
}
