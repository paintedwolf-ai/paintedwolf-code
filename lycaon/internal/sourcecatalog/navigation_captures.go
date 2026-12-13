package sourcecatalog

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
)

const (
	defaultCaptureCacheEntries = 4096
	defaultCaptureCacheBytes   = 32 << 20
	defaultCaptureMaxFileBytes = 256 * 1024
)

// CaptureDefinition is one bounded declaration record retained for navigation
// reach and same-name ambiguity accounting.
type CaptureDefinition struct {
	Kind      string
	Name      string
	NameLine  int
	FirstLine int
	LastLine  int
	StartByte int
	EndByte   int
}

// CaptureCall is one grammar-confirmed call-site capture retained for reach.
type CaptureCall struct {
	Name      string
	Line      int
	StartByte int
	EndByte   int
}

// FileCapture is the bounded per-file-revision capture payload cached for
// snapshot-bound navigation queries.
type FileCapture struct {
	Language        string
	Definitions     []CaptureDefinition
	Calls           []CaptureCall
	ParseIncomplete bool
	ParseFailed     bool
	FailureReason   string
}

// CaptureAnalyzer parses one pinned file revision into its FileCapture.
type CaptureAnalyzer func(ctx context.Context, path string, src []byte) (FileCapture, error)

// CaptureStats reports bounded cache retention, parse counts, and prefilter
// discharges for navigation capture lookups.
type CaptureStats struct {
	Entries          int
	Bytes            int64
	Hits             int64
	Misses           int64
	Joins            int64
	Parses           int64
	Evictions        int64
	PrefilterChecked int64
	PrefilterPruned  int64
	BackgroundBuilds int64
}

type captureCacheKey struct {
	scopeID   string
	rootPath  string
	relPath   string
	contentID string
}

type captureCacheEntry struct {
	key     captureCacheKey
	capture FileCapture
	bytes   int64
}

type captureFlight struct {
	done    chan struct{}
	capture FileCapture
	err     error
}

// CaptureIndex owns the bounded per-scope/per-revision capture cache and shared
// background preparation flights for source navigation.
type CaptureIndex struct {
	mu         sync.Mutex
	entries    map[captureCacheKey]*list.Element
	order      *list.List
	flights    map[captureCacheKey]*captureFlight
	preps      map[string]*ReachPreparation
	maxEntries int
	maxBytes   int64
	bytes      int64
	hits       int64
	misses     int64
	joins      int64
	evictions  int64

	parses           atomic.Int64
	prefilterChecked atomic.Int64
	prefilterPruned  atomic.Int64
	backgroundBuilds atomic.Int64

	literals *LiteralSearch
	broker   *backgroundwork.Broker
}

// NewCaptureIndex creates a bounded CaptureIndex backed by the given literal
// search prefilter and background work broker.
func NewCaptureIndex(literals *LiteralSearch, broker *backgroundwork.Broker, maxEntries int, maxBytes int64) *CaptureIndex {
	if maxEntries <= 0 {
		maxEntries = defaultCaptureCacheEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultCaptureCacheBytes
	}
	if broker == nil {
		broker = backgroundwork.Process()
	}
	return &CaptureIndex{
		entries:    make(map[captureCacheKey]*list.Element),
		order:      list.New(),
		flights:    make(map[captureCacheKey]*captureFlight),
		preps:      make(map[string]*ReachPreparation),
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
		literals:   literals,
		broker:     broker,
	}
}

// Stats returns a consistent snapshot of retention and work counters.
func (idx *CaptureIndex) Stats() CaptureStats {
	if idx == nil {
		return CaptureStats{}
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return CaptureStats{
		Entries:          idx.order.Len(),
		Bytes:            idx.bytes,
		Hits:             idx.hits,
		Misses:           idx.misses,
		Joins:            idx.joins,
		Parses:           idx.parses.Load(),
		Evictions:        idx.evictions,
		PrefilterChecked: idx.prefilterChecked.Load(),
		PrefilterPruned:  idx.prefilterPruned.Load(),
		BackgroundBuilds: idx.backgroundBuilds.Load(),
	}
}

// InvalidateRoot drops cached captures for rootPath (or specific relative paths
// under rootPath when paths is non-empty). Pinned snapshots that already read
// their bytes are unaffected.
func (idx *CaptureIndex) InvalidateRoot(rootPath string, paths ...string) {
	if idx == nil {
		return
	}
	rootPath = cleanAbs(rootPath)
	if rootPath == "" {
		return
	}
	var pathSet map[string]struct{}
	if len(paths) > 0 {
		pathSet = make(map[string]struct{}, len(paths))
		for _, p := range paths {
			clean := filepath.ToSlash(strings.TrimSpace(p))
			if clean != "" {
				pathSet[clean] = struct{}{}
			}
		}
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for k, elem := range idx.entries {
		if k.rootPath != rootPath {
			continue
		}
		if len(pathSet) > 0 {
			if _, ok := pathSet[k.relPath]; !ok {
				continue
			}
		}
		ent := elem.Value.(*captureCacheEntry)
		delete(idx.entries, k)
		idx.order.Remove(elem)
		idx.bytes -= ent.bytes
	}
}

// InvalidateScope drops all cached captures and cancels active preparations for
// scopeID (for example when a session or grant is revoked).
func (idx *CaptureIndex) InvalidateScope(scopeID string) {
	if idx == nil || strings.TrimSpace(scopeID) == "" {
		return
	}
	idx.mu.Lock()
	for k, elem := range idx.entries {
		if k.scopeID != scopeID {
			continue
		}
		ent := elem.Value.(*captureCacheEntry)
		delete(idx.entries, k)
		idx.order.Remove(elem)
		idx.bytes -= ent.bytes
	}
	var toCancel []*ReachPreparation
	for key, prep := range idx.preps {
		if prep.scopeID == scopeID {
			toCancel = append(toCancel, prep)
			delete(idx.preps, key)
		}
	}
	idx.mu.Unlock()
	for _, prep := range toCancel {
		prep.cancel()
	}
}

// lookupOrParse returns cached captures for key or runs analyzer once under
// single-flight coalescing.
func (idx *CaptureIndex) lookupOrParse(
	ctx context.Context,
	key captureCacheKey,
	readBytes func(context.Context) ([]byte, error),
	analyzer CaptureAnalyzer,
) (FileCapture, error) {
	if ctx.Err() != nil {
		return FileCapture{}, ctx.Err()
	}
	var flight *captureFlight
	for {
		if ctx.Err() != nil {
			return FileCapture{}, ctx.Err()
		}
		idx.mu.Lock()
		if elem := idx.entries[key]; elem != nil {
			idx.hits++
			idx.order.MoveToFront(elem)
			capCopy := cloneFileCapture(elem.Value.(*captureCacheEntry).capture)
			idx.mu.Unlock()
			return capCopy, nil
		}
		if active := idx.flights[key]; active != nil {
			idx.joins++
			idx.mu.Unlock()
			select {
			case <-ctx.Done():
				return FileCapture{}, ctx.Err()
			case <-active.done:
				if active.err != nil && ctx.Err() == nil && active.err == context.Canceled {
					continue
				}
				return cloneFileCapture(active.capture), active.err
			}
		}
		flight = &captureFlight{done: make(chan struct{})}
		idx.flights[key] = flight
		idx.misses++
		idx.mu.Unlock()
		break
	}

	var (
		captured FileCapture
		err      error
	)
	src, readErr := readBytes(ctx)
	if readErr != nil {
		err = readErr
	} else {
		idx.parses.Add(1)
		captured, err = analyzer(ctx, key.relPath, src)
	}
	retained := cloneFileCapture(captured)
	weight := fileCaptureBytes(key, retained)

	idx.mu.Lock()
	flight.capture = retained
	flight.err = err
	if err == nil && ctx.Err() == nil && !retained.ParseIncomplete && !retained.ParseFailed && weight <= idx.maxBytes/4 {
		idx.storeLocked(key, retained, weight)
	}
	delete(idx.flights, key)
	close(flight.done)
	idx.mu.Unlock()
	return cloneFileCapture(retained), err
}

func (idx *CaptureIndex) storeLocked(key captureCacheKey, cap FileCapture, weight int64) {
	if existing := idx.entries[key]; existing != nil {
		old := existing.Value.(*captureCacheEntry)
		idx.bytes -= old.bytes
		old.capture = cap
		old.bytes = weight
		idx.bytes += weight
		idx.order.MoveToFront(existing)
	} else {
		ent := &captureCacheEntry{key: key, capture: cap, bytes: weight}
		idx.entries[key] = idx.order.PushFront(ent)
		idx.bytes += weight
	}
	for idx.order.Len() > idx.maxEntries || idx.bytes > idx.maxBytes {
		oldest := idx.order.Back()
		if oldest == nil {
			return
		}
		old := oldest.Value.(*captureCacheEntry)
		delete(idx.entries, old.key)
		idx.order.Remove(oldest)
		idx.bytes -= old.bytes
		idx.evictions++
	}
}

func pinnedContentIdentity(f PinnedFile) string {
	if d := strings.TrimSpace(f.ContentDigest); d != "" {
		return "digest:" + d
	}
	if len(f.OverlayBytes) > 0 {
		sum := sha256.Sum256(f.OverlayBytes)
		return "overlay:" + hex.EncodeToString(sum[:16])
	}
	if f.Version.Known {
		return fmt.Sprintf("obs:%d:%d:%d:%d:%d", f.Version.Size, f.Version.MtimeNS, f.Version.CtimeNS, f.Version.Identity.Device, f.Version.Identity.Inode)
	}
	return fmt.Sprintf("meta:%d:%d", f.Size, f.Entry.Modified.UnixNano())
}

func fileCaptureBytes(key captureCacheKey, c FileCapture) int64 {
	size := int64(128 + len(key.scopeID) + len(key.rootPath) + len(key.relPath) + len(key.contentID) + len(c.Language) + len(c.FailureReason))
	for _, d := range c.Definitions {
		size += int64(64 + len(d.Kind) + len(d.Name))
	}
	for _, call := range c.Calls {
		size += int64(48 + len(call.Name))
	}
	return max(size, 1)
}

func cloneFileCapture(c FileCapture) FileCapture {
	out := c
	if len(c.Definitions) > 0 {
		out.Definitions = append([]CaptureDefinition(nil), c.Definitions...)
	}
	if len(c.Calls) > 0 {
		out.Calls = append([]CaptureCall(nil), c.Calls...)
	}
	return out
}

func hasObservation(obs fspath.FileObservation) bool {
	return obs.Known && obs.Size > 0 && obs.Links > 0
}
