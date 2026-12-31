package declindex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
)

func contentSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// boundedWorkers is the file concurrency for one lookup. Background warming
// leaves most of the machine to whatever else runs.
func boundedWorkers(background bool) int {
	if background {
		return min(max(runtime.GOMAXPROCS(0)/4, 1), 4)
	}
	return min(max(runtime.GOMAXPROCS(0), 1), 16)
}

// persistedRows verifies stored rows against live files.
type persistedRows struct {
	osRoot  *os.Root
	opener  *rootFileOpener
	stampOf func(os.FileInfo) FileStamp
	floorOf func(*os.File) ChangeFloor
	// keepFailures also accepts a stored failure to read or analyze a file that
	// has not changed. Otherwise such a file is tried again.
	keepFailures bool
	dirty        dirtySnapshot
	maxFileBytes int64
}

func (p persistedRows) maxBytes() int64 {
	if p.maxFileBytes > 0 {
		return p.maxFileBytes
	}
	return MaxFileBytes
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
	// Membership-only discoveries carry no metadata. Verify their stored key
	// against the live entry, never against an old directory listing.
	if f.RevisionKey == "" {
		f.CatalogMetaOnly = true
	}
	if p.dirty.requiredSeq(f.Path) > p.dirty.verifiedSeq(f.Path) {
		rec.settled = false
	}
	if rec.contentSHA256 == "" {
		unchanged := f.RevisionKey == rec.revisionKey || f.CatalogMetaOnly && strings.HasPrefix(rec.revisionKey, f.RevisionKey)
		return verdict{reuse: p.keepFailures && rec.state == DeclarationStateError && unchanged}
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
	digest, _, err := digestWithRest(nil, file)
	if err != nil || digest != rec.contentSHA256 {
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

// wordsIn gives which of the words each file holds. A file that cannot be
// looked through is left out.
func (p persistedRows) wordsIn(ctx context.Context, paths []string, of map[string]bool) map[string]map[string]bool {
	held := make([]map[string]bool, len(paths))
	eachIndex(ctx, len(paths), boundedWorkers(false), func(i int) {
		file, err := openRegularInRoot(p.osRoot, p.opener, filepath.FromSlash(paths[i]))
		if err != nil {
			return
		}
		defer func() { _ = file.Close() }()
		limit := p.maxBytes()
		text, err := io.ReadAll(io.LimitReader(file, limit+1))
		if err == nil && int64(len(text)) <= limit {
			held[i] = filefacts.WordsOf(string(text), of)
		}
	})
	found := make(map[string]map[string]bool, len(paths))
	for i, words := range held {
		if words != nil {
			found[paths[i]] = words
		}
	}
	return found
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
