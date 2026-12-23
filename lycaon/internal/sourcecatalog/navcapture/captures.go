package navcapture

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/litprefilter"
	"github.com/lycaon/lycaon/internal/sharedcall"
)

// LiteralPruner is the narrow exact-revision negative prefilter port satisfied
// by sourcecatalog.LiteralSearch.
type LiteralPruner interface {
	CanPrunePath(rootPath string, req litprefilter.Requirement, relPath string, version fspath.FileObservation) bool
}

// ErrScopeInvalidated reports that a capture lookup was fenced by scope
// invalidation before its result could be cached or delivered.
var (
	ErrScopeInvalidated = errors.New("sourcecatalog: scope invalidated")
	ErrStalePin         = errors.New("sourcecatalog: pinned content changed")
	ErrSizeCapExceeded  = errors.New("sourcecatalog: file exceeds size cap")
	ErrParseFailed      = errors.New("sourcecatalog: parse failed")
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

// CaptureStats reports bounded cache retention, active-build retention, parse
// counts, and prefilter discharges for navigation capture lookups.
type CaptureStats struct {
	Entries          int
	Bytes            int64 // CacheBytes + ActiveBuildBytes
	PeakBytes        int64 // actual high-water mark of CacheBytes + ActiveBuildBytes
	CacheBytes       int64
	ActiveBuildBytes int64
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

// captureFlight is one shared read and parse. CaptureIndex.mu guards invalidated.
type captureFlight struct {
	invalidationGen uint64
	invalidated     bool
	parse           *sharedcall.Call[FileCapture]
}

// CaptureIndex owns the bounded per-scope/per-revision capture cache and shared
// background preparation flights for source navigation.
type CaptureIndex struct {
	mu      sync.Mutex
	entries map[captureCacheKey]*list.Element
	order   *list.List
	flights map[captureCacheKey]*captureFlight
	// scopeInvalidationGens tracks a local scope invalidation generation per
	// scopeID that advances only on explicit InvalidateScope calls. It is
	// distinct from repochange filesystem freshness: snapshot/content pins
	// establish file identity, and generation equality never proves filesystem
	// freshness.
	scopeInvalidationGens map[string]uint64
	builds                map[string]*snapshotBuild
	maxEntries            int
	maxBytes              int64
	bytes                 int64
	activeBytes           int64
	peakBytes             int64
	hits                  int64
	misses                int64
	joins                 int64
	evictions             int64

	parses           atomic.Int64
	prefilterChecked atomic.Int64
	prefilterPruned  atomic.Int64
	backgroundBuilds atomic.Int64

	literals LiteralPruner
	broker   *backgroundwork.Broker
}

// NewCaptureIndex creates a bounded CaptureIndex backed by the given literal
// search prefilter and background work broker.
func NewCaptureIndex(literals LiteralPruner, broker *backgroundwork.Broker, maxEntries int, maxBytes int64) *CaptureIndex {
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
		entries:               make(map[captureCacheKey]*list.Element),
		order:                 list.New(),
		flights:               make(map[captureCacheKey]*captureFlight),
		scopeInvalidationGens: make(map[string]uint64),
		builds:                make(map[string]*snapshotBuild),
		maxEntries:            maxEntries,
		maxBytes:              maxBytes,
		literals:              literals,
		broker:                broker,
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
		Bytes:            idx.bytes + idx.activeBytes,
		PeakBytes:        idx.peakBytes,
		CacheBytes:       idx.bytes,
		ActiveBuildBytes: idx.activeBytes,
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

// reserveActiveBytes charges active snapshot-build/subscriber retention against
// the shared byte budget, evicting LRU cache entries as needed. Returns false
// when the shared budget cannot accommodate delta.
func (idx *CaptureIndex) reserveActiveBytes(delta int64) bool {
	if idx == nil || delta <= 0 {
		return true
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for idx.bytes+idx.activeBytes+delta > idx.maxBytes {
		oldest := idx.order.Back()
		if oldest == nil {
			return false
		}
		old := oldest.Value.(*captureCacheEntry)
		delete(idx.entries, old.key)
		idx.order.Remove(oldest)
		idx.bytes -= old.bytes
		idx.evictions++
	}
	idx.activeBytes += delta
	if total := idx.bytes + idx.activeBytes; total > idx.peakBytes {
		idx.peakBytes = total
	}
	return true
}

func (idx *CaptureIndex) releaseActiveBytes(delta int64) {
	if idx == nil || delta <= 0 {
		return
	}
	idx.mu.Lock()
	idx.activeBytes -= delta
	if idx.activeBytes < 0 {
		idx.activeBytes = 0
	}
	idx.mu.Unlock()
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

// InvalidateScope atomically fences scopeID by advancing its local scope
// invalidation generation, dropping cached entries, marking in-flight parses
// invalidated so they cannot repopulate the cache or satisfy waiters, and
// canceling active snapshot builds for scopeID while leaving unaffected scopes
// untouched. This generation is local to CaptureIndex and distinct from
// repochange filesystem freshness.
func (idx *CaptureIndex) InvalidateScope(scopeID string) {
	if idx == nil || strings.TrimSpace(scopeID) == "" {
		return
	}
	idx.mu.Lock()
	idx.scopeInvalidationGens[scopeID]++
	for k, elem := range idx.entries {
		if k.scopeID != scopeID {
			continue
		}
		ent := elem.Value.(*captureCacheEntry)
		delete(idx.entries, k)
		idx.order.Remove(elem)
		idx.bytes -= ent.bytes
	}
	for k, fl := range idx.flights {
		if k.scopeID == scopeID {
			fl.invalidated = true
			delete(idx.flights, k)
		}
	}
	var toCancel []*snapshotBuild
	for key, b := range idx.builds {
		if b.scopeID == scopeID {
			toCancel = append(toCancel, b)
			delete(idx.builds, key)
		}
	}
	idx.mu.Unlock()
	for _, b := range toCancel {
		b.invalidate()
	}
}

// ScopeInvalidationGen returns the current local invalidation generation for
// scopeID. Snapshot/content pins establish file identity; generation equality
// only proves InvalidateScope has not revoked scopeID and never proves
// filesystem freshness.
func (idx *CaptureIndex) ScopeInvalidationGen(scopeID string) uint64 {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	return idx.scopeInvalidationGens[scopeID]
}

func (idx *CaptureIndex) isScopeFenced(scopeID string, expectedGen uint64) bool {
	if idx == nil {
		return false
	}
	return idx.ScopeInvalidationGen(scopeID) != expectedGen
}

// lookupCached returns an already-cached capture for key without counting
// against foreground parse budgets, fenced against concurrent InvalidateScope.
func (idx *CaptureIndex) lookupCached(expectedGen uint64, key captureCacheKey) (FileCapture, bool, error) {
	if idx == nil {
		return FileCapture{}, false, nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.scopeInvalidationGens[key.scopeID] != expectedGen {
		return FileCapture{}, false, ErrScopeInvalidated
	}
	if elem := idx.entries[key]; elem != nil {
		idx.hits++
		idx.order.MoveToFront(elem)
		return cloneFileCapture(elem.Value.(*captureCacheEntry).capture), true, nil
	}
	return FileCapture{}, false, nil
}

// lookupOrParse returns cached captures for key or joins the one flight that
// reads and parses it, fenced against concurrent InvalidateScope calls relative
// to expectedGen. It holds no permit while it waits.
func (idx *CaptureIndex) lookupOrParse(
	ctx context.Context,
	permit *preparationPermit,
	expectedGen uint64,
	key captureCacheKey,
	readBytes pinnedReader,
	analyzer CaptureAnalyzer,
) (FileCapture, error) {
	if ctx.Err() != nil {
		return FileCapture{}, ctx.Err()
	}
	idx.mu.Lock()
	if idx.scopeInvalidationGens[key.scopeID] != expectedGen {
		idx.mu.Unlock()
		return FileCapture{}, ErrScopeInvalidated
	}
	if elem := idx.entries[key]; elem != nil {
		idx.hits++
		idx.order.MoveToFront(elem)
		capCopy := cloneFileCapture(elem.Value.(*captureCacheEntry).capture)
		idx.mu.Unlock()
		return capCopy, nil
	}
	flight := idx.flights[key]
	if flight != nil && flight.invalidationGen == expectedGen && !flight.invalidated && flight.parse.Join() {
		idx.joins++
		idx.mu.Unlock()
		permit.drop()
	} else {
		flight = &captureFlight{invalidationGen: expectedGen}
		idx.flights[key] = flight
		idx.misses++
		granted := permit.handOff()
		flight.parse = sharedcall.Start(ctx, func(ctx context.Context) (FileCapture, error) {
			return idx.runFlight(ctx, flight, key, granted, readBytes, analyzer)
		})
		idx.mu.Unlock()
	}

	captured, parseErr := flight.parse.Wait(ctx)
	if err := permit.acquire(ctx, backgroundwork.ResourceCPU); err != nil {
		return FileCapture{}, err
	}
	if idx.isScopeFenced(key.scopeID, expectedGen) {
		return FileCapture{}, ErrScopeInvalidated
	}
	return cloneFileCapture(captured), parseErr
}

// runFlight reads and parses one file for every caller of the flight.
func (idx *CaptureIndex) runFlight(ctx context.Context, flight *captureFlight, key captureCacheKey, permit *preparationPermit, readBytes pinnedReader, analyzer CaptureAnalyzer) (FileCapture, error) {
	defer func() {
		permit.drop()
		idx.mu.Lock()
		if idx.flights[key] == flight {
			delete(idx.flights, key)
		}
		idx.mu.Unlock()
	}()
	captured, err := idx.readAndParse(ctx, key, permit, readBytes, analyzer)
	if err == nil {
		err = ctx.Err()
	}
	retained := cloneFileCapture(captured)
	weight := fileCaptureBytes(key, retained)

	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.scopeInvalidationGens[key.scopeID] != flight.invalidationGen || flight.invalidated {
		return FileCapture{}, ErrScopeInvalidated
	}
	if err == nil && !retained.ParseIncomplete && !retained.ParseFailed && weight <= idx.maxBytes/4 {
		idx.storeLocked(key, retained, weight)
	}
	return retained, err
}

func (idx *CaptureIndex) readAndParse(ctx context.Context, key captureCacheKey, permit *preparationPermit, readBytes pinnedReader, analyzer CaptureAnalyzer) (FileCapture, error) {
	src, err := readBytes(ctx, permit)
	if err != nil {
		return FileCapture{}, err
	}
	idx.parses.Add(1)
	captured, err := analyzer(ctx, key.relPath, src)
	if err != nil && !isNonParseCaptureError(err) {
		err = fmt.Errorf("%w: %w", ErrParseFailed, err)
	}
	return captured, err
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
	for idx.order.Len() > idx.maxEntries || idx.bytes+idx.activeBytes > idx.maxBytes {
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
	if total := idx.bytes + idx.activeBytes; total > idx.peakBytes {
		idx.peakBytes = total
	}
}

func pinnedContentIdentity(f PinnedFile) (string, string) {
	if f.OverlayBytes != nil {
		sum := sha256.Sum256(f.OverlayBytes)
		hexSum := hex.EncodeToString(sum[:])
		if d := normalizeDigest(f.ContentDigest); d != "" && d != hexSum {
			return "", "stale_pin"
		}
		return "overlay:" + hexSum, ""
	}
	if d := normalizeDigest(f.ContentDigest); d != "" {
		return "digest:" + d, ""
	}
	if f.Version.Known && f.Version.Links > 0 {
		return fmt.Sprintf("obs:%d:%d:%d:%d:%d", f.Version.Size, f.Version.Changed, f.Version.Links, f.Version.Identity.Device, f.Version.Identity.Inode), ""
	}
	return "", "missing_pin"
}

func normalizeDigest(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = strings.TrimPrefix(d, "sha256:")
	return d
}

// pinnedReader reads one pinned file under the permit of the work that calls it.
type pinnedReader func(context.Context, *preparationPermit) ([]byte, error)

// verifiedPinnedReader wraps a PinnedFile's reader to verify actual bytes
// against the authoritative pin (ContentDigest or FileObservation) and
// maxFileBytes BEFORE parsing or caching.
func verifiedPinnedReader(file PinnedFile, rel string, maxFileBytes int64) (pinnedReader, bool) {
	if file.OverlayBytes != nil {
		if int64(len(file.OverlayBytes)) > maxFileBytes {
			return func(context.Context, *preparationPermit) ([]byte, error) { return nil, ErrSizeCapExceeded }, true
		}
		if want := normalizeDigest(file.ContentDigest); want != "" {
			sum := sha256.Sum256(file.OverlayBytes)
			if hex.EncodeToString(sum[:]) != want {
				return func(context.Context, *preparationPermit) ([]byte, error) { return nil, ErrStalePin }, true
			}
		}
		pinned := append([]byte(nil), file.OverlayBytes...)
		return func(context.Context, *preparationPermit) ([]byte, error) { return pinned, nil }, true
	}
	if file.ReadBytes == nil {
		return nil, false
	}
	wantDigest := normalizeDigest(file.ContentDigest)
	obs := file.Version
	rootPath := cleanAbs(file.RootPath)
	return func(ctx context.Context, permit *preparationPermit) ([]byte, error) {
		src, err := permit.read(ctx, file.ReadBytes, maxFileBytes)
		if permit != nil && err == nil {
			defer permit.build.index.releaseActiveBytes(int64(cap(src)))
		}
		if err != nil {
			return nil, err
		}
		if int64(len(src)) > maxFileBytes {
			return nil, ErrSizeCapExceeded
		}
		if wantDigest != "" {
			sum := sha256.Sum256(src)
			if hex.EncodeToString(sum[:]) != wantDigest {
				return nil, ErrStalePin
			}
			return src, nil
		}
		if obs.Known {
			if int64(len(src)) != obs.Size {
				return nil, ErrStalePin
			}
			if rootPath != "" && rel != "" {
				info, statErr := permit.stat(ctx, filepath.Join(rootPath, filepath.FromSlash(rel)))
				if permit != nil && permit.release == nil {
					return nil, statErr
				}
				if statErr != nil || fspath.ObserveFile(info) != obs {
					return nil, ErrStalePin
				}
			}
			return src, nil
		}
		return nil, ErrStalePin
	}, true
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

func isNonParseCaptureError(err error) bool {
	return errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrScopeInvalidated) ||
		errors.Is(err, ErrStalePin) ||
		errors.Is(err, ErrSizeCapExceeded) ||
		errors.Is(err, errReadQuota)
}

func hasObservation(obs fspath.FileObservation) bool {
	return obs.Known && obs.Size > 0 && obs.Links > 0
}

func cleanAbs(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return filepath.Clean(trimmed)
	}
	return filepath.Clean(abs)
}
