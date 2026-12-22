package scratchexport

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"sync"
)

// DefaultSpillCeilingBytes is the default per-export byte ceiling (64 MiB) when
// no tighter configured spill ceiling is supplied.
const DefaultSpillCeilingBytes int64 = 64 << 20

// EffectiveCeiling returns the minimum of the configured spill ceiling (default
// 64 MiB when <= 0), available scratch quota (ignored when < 0), and producer
// limit (ignored when <= 0).
func EffectiveCeiling(configuredSpillCeiling, availableQuota, producerLimit int64) int64 {
	limit := configuredSpillCeiling
	if limit <= 0 {
		limit = DefaultSpillCeilingBytes
	}
	if availableQuota >= 0 && availableQuota < limit {
		limit = availableQuota
	}
	if producerLimit > 0 && producerLimit < limit {
		limit = producerLimit
	}
	if limit < 0 {
		return 0
	}
	return limit
}

// Quota accounts for session scratch bytes across concurrent exports and
// settles committed exports exactly once across retries, failures after rename,
// and restarts.
type Quota interface {
	// Available reports remaining scratch bytes available for sessionID.
	// Returning a negative value means quota is unbounded by this tracker.
	Available(ctx context.Context, sessionID string) (int64, error)
	// Reserve holds bytes for an in-flight occurrence. Callers must either call
	// Settle on publication or release() on pre-rename failure/cancel.
	Reserve(ctx context.Context, sessionID, occurrenceID string, bytes int64) (release func(), err error)
	// Hold idempotently records a conservative quota hold for an unresolved
	// on-disk entry (e.g. an ambiguous staged file across restart) so another
	// invocation cannot consume those bytes until reconciliation clears it.
	Hold(ctx context.Context, sessionID, occurrenceID string, bytes int64) error
	// ReleaseHold clears a previously recorded hold for occurrenceID once the
	// unresolved on-disk entry is gone.
	ReleaseHold(sessionID, occurrenceID string)
	// Settle charges finalBytes for occurrenceID exactly once, converting any
	// active reservation into committed usage. Repeated calls for the same
	// (sessionID, occurrenceID) are idempotent no-ops.
	Settle(ctx context.Context, sessionID, occurrenceID string, finalBytes int64) error
}

// MeasureScratchDirBytes sums regular file sizes currently occupied inside
// scratchRoot, skipping symlinks, non-regular entries, and the private
// InternalDirName staging area so in-flight staged files are not double-counted
// against active reservations or holds.
func MeasureScratchDirBytes(scratchRoot string) (int64, error) {
	return MeasureScratchDirBytesContext(context.Background(), scratchRoot)
}

// MeasureScratchDirBytesContext sums regular file sizes inside scratchRoot
// while respecting ctx cancellation. A missing scratchRoot is a proven empty
// root (0, nil); any other walk or stat failure is returned as an error.
func MeasureScratchDirBytesContext(ctx context.Context, scratchRoot string) (int64, error) {
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(scratchRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		if walkErr != nil {
			if errors.Is(walkErr, fs.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			if path != scratchRoot && d.Name() == InternalDirName {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if size := info.Size(); size > 0 {
			total += size
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	return total, err
}

type quotaScan struct {
	done chan struct{}
	gen  uint64
	err  error
}

type sessionQuotaEntry struct {
	gen       uint64
	used      int64
	epoch     uint64
	diskKnown bool
	reserved  map[string]int64
	settled   map[string]int64
}

// SessionQuota is a thread-safe per-session byte quota tracker with idempotent
// per-occurrence settlement and optional live disk-usage reconciliation.
type SessionQuota struct {
	maxBytes int64
	diskUsed func(ctx context.Context, sessionID string) (int64, error)

	// Package-private test hooks for deterministic interleaving without sleeps.
	afterRefreshHook func(sessionID string)
	beforeWaitHook   func(sessionID string, attempt int)
	afterWaitHook    func(sessionID string, attempt int)

	mu         sync.Mutex
	nextGen    uint64
	sessions   map[string]*sessionQuotaEntry
	activeScan map[string]*quotaScan
}

// NewSessionQuota creates a per-session scratch quota capped at maxBytes.
func NewSessionQuota(maxBytes int64) *SessionQuota {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &SessionQuota{
		maxBytes:   maxBytes,
		sessions:   make(map[string]*sessionQuotaEntry),
		activeScan: make(map[string]*quotaScan),
	}
}

func (q *SessionQuota) ensureSessionLocked(sessionID string) *sessionQuotaEntry {
	if entry := q.sessions[sessionID]; entry != nil {
		return entry
	}
	q.nextGen++
	entry := &sessionQuotaEntry{
		gen:      q.nextGen,
		reserved: make(map[string]int64),
		settled:  make(map[string]int64),
	}
	q.sessions[sessionID] = entry
	return entry
}

// SetDiskUsageFunc installs a live occupied-bytes reader for session scratch
// directories so existing files, deletions, clears, and restarts are reflected
// accurately without resetting live charges or leaking deleted bytes.
// A proven empty root must return (0, nil); measurement failures must return a
// non-nil error so unknown usage never becomes free space.
func (q *SessionQuota) SetDiskUsageFunc(fn func(ctx context.Context, sessionID string) (int64, error)) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.diskUsed = fn
	q.mu.Unlock()
}

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (q *SessionQuota) refreshDiskUsed(ctx context.Context, sessionID string) (uint64, error) {
	const maxWaitAttempts = 2
	for attempt := 0; attempt < maxWaitAttempts; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return 0, ctx.Err()
		}
		q.mu.Lock()
		fn := q.diskUsed
		if fn == nil {
			q.mu.Unlock()
			return 0, nil
		}
		if existing := q.activeScan[sessionID]; existing != nil {
			beforeWait := q.beforeWaitHook
			waitHook := q.afterWaitHook
			q.mu.Unlock()
			if beforeWait != nil {
				beforeWait(sessionID, attempt)
			}
			if ctx == nil {
				<-existing.done
			} else {
				select {
				case <-existing.done:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}
			if waitHook != nil {
				waitHook(sessionID, attempt)
			}
			if existing.err == nil {
				return existing.gen, nil
			}
			if isContextErr(existing.err) && (ctx == nil || ctx.Err() == nil) {
				continue
			}
			return 0, existing.err
		}
		entry := q.ensureSessionLocked(sessionID)
		scan := &quotaScan{done: make(chan struct{})}
		q.activeScan[sessionID] = scan
		startGen := entry.gen
		startEpoch := entry.epoch
		q.mu.Unlock()

		return q.runLeaderScan(ctx, sessionID, fn, scan, startGen, startEpoch)
	}
	return 0, fmt.Errorf("%w: disk usage measurement superseded by cancelled scans", ErrScratchUnavailable)
}

func (q *SessionQuota) runLeaderScan(
	ctx context.Context,
	sessionID string,
	fn func(ctx context.Context, sessionID string) (int64, error),
	scan *quotaScan,
	startGen uint64,
	startEpoch uint64,
) (uint64, error) {
	const maxColdAttempts = 2
	var finalGen uint64
	var finalErr error
	defer func() {
		q.mu.Lock()
		if q.activeScan[sessionID] == scan {
			delete(q.activeScan, sessionID)
		}
		scan.gen = finalGen
		scan.err = finalErr
		close(scan.done)
		q.mu.Unlock()
	}()

	for coldAttempt := 0; coldAttempt < maxColdAttempts; coldAttempt++ {
		if ctx != nil && ctx.Err() != nil {
			finalErr = ctx.Err()
			return 0, finalErr
		}
		bytes, err := fn(ctx, sessionID)

		q.mu.Lock()
		cur := q.sessions[sessionID]
		if cur == nil || cur.gen != startGen {
			q.mu.Unlock()
			finalErr = fmt.Errorf("%w: session disposed during quota measurement", ErrScratchUnavailable)
			return 0, finalErr
		}
		if err != nil {
			q.mu.Unlock()
			finalErr = err
			return 0, finalErr
		}
		if bytes < 0 {
			bytes = 0
		}
		if cur.epoch == startEpoch {
			cur.used = bytes
			cur.diskKnown = true
			cur.epoch++
			finalGen = cur.gen
			q.mu.Unlock()
			return finalGen, nil
		}
		if !cur.diskKnown && coldAttempt == 0 {
			// Cold-start scan raced with a concurrent Settle/SetUsed: keep this
			// singleflight scan open so waiters stay blocked until the replacement
			// scan yields a coherent measurement for startGen.
			startEpoch = cur.epoch
			q.mu.Unlock()
			continue
		}
		if cur.diskKnown {
			if bytes > cur.used {
				cur.used = bytes
			}
			finalGen = cur.gen
			q.mu.Unlock()
			return finalGen, nil
		}
		q.mu.Unlock()
		finalErr = fmt.Errorf("%w: session quota state changed repeatedly before coherent measurement", ErrScratchUnavailable)
		return 0, finalErr
	}
	finalErr = fmt.Errorf("%w: exhausted bounded quota measurement attempts", ErrScratchUnavailable)
	return 0, finalErr
}

// SetUsed initializes or refreshes committed usage for sessionID.
func (q *SessionQuota) SetUsed(sessionID string, bytes int64) {
	if q == nil {
		return
	}
	if bytes < 0 {
		bytes = 0
	}
	q.mu.Lock()
	entry := q.ensureSessionLocked(sessionID)
	entry.used = bytes
	entry.epoch++
	q.mu.Unlock()
}

// Used returns committed bytes for sessionID.
func (q *SessionQuota) Used(sessionID string) int64 {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if entry := q.sessions[sessionID]; entry != nil {
		return entry.used
	}
	return 0
}

// Reserved returns in-flight reserved bytes for sessionID.
func (q *SessionQuota) Reserved(sessionID string) int64 {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.reservedSumLocked(q.sessions[sessionID])
}

func (q *SessionQuota) reservedSumLocked(entry *sessionQuotaEntry) int64 {
	if entry == nil {
		return 0
	}
	var total int64
	for _, n := range entry.reserved {
		total += n
	}
	return total
}

// Available implements Quota.
func (q *SessionQuota) Available(ctx context.Context, sessionID string) (int64, error) {
	if q == nil {
		return -1, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	measuredGen, err := q.refreshDiskUsed(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	if q.afterRefreshHook != nil {
		q.afterRefreshHook(sessionID)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	entry := q.sessions[sessionID]
	if q.diskUsed != nil && (entry == nil || entry.gen != measuredGen || !entry.diskKnown) {
		return 0, fmt.Errorf("%w: session quota state superseded before read", ErrScratchUnavailable)
	}
	var used int64
	if entry != nil {
		used = entry.used
	}
	avail := q.maxBytes - used - q.reservedSumLocked(entry)
	if avail < 0 {
		return 0, nil
	}
	return avail, nil
}

// Reserve implements Quota.
func (q *SessionQuota) Reserve(ctx context.Context, sessionID, occurrenceID string, bytes int64) (func(), error) {
	if q == nil {
		return func() {}, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if bytes < 0 {
		return nil, fmt.Errorf("%w: negative reservation %d", ErrQuotaExceeded, bytes)
	}
	measuredGen, err := q.refreshDiskUsed(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if q.afterRefreshHook != nil {
		q.afterRefreshHook(sessionID)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	var entry *sessionQuotaEntry
	if q.diskUsed != nil {
		entry = q.sessions[sessionID]
		if entry == nil || entry.gen != measuredGen || !entry.diskKnown {
			return nil, fmt.Errorf("%w: session quota state superseded before admission", ErrScratchUnavailable)
		}
	} else {
		entry = q.ensureSessionLocked(sessionID)
	}
	if _, done := entry.settled[occurrenceID]; done {
		return func() {}, nil
	}
	existing := entry.reserved[occurrenceID]
	delta := bytes - existing
	avail := q.maxBytes - entry.used - q.reservedSumLocked(entry)
	if delta > avail {
		return nil, fmt.Errorf("%w: need %d bytes, %d available of %d", ErrQuotaExceeded, bytes, max(0, avail), q.maxBytes)
	}
	entry.reserved[occurrenceID] = bytes
	admittedGen := entry.gen

	release := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		cur := q.sessions[sessionID]
		if cur == nil || cur.gen != admittedGen {
			return
		}
		if _, done := cur.settled[occurrenceID]; done {
			return
		}
		delete(cur.reserved, occurrenceID)
	}
	return release, nil
}

// Hold implements Quota with idempotent per-occurrence conservative holds.
func (q *SessionQuota) Hold(ctx context.Context, sessionID, occurrenceID string, bytes int64) error {
	if q == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if bytes < 0 {
		bytes = 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	entry := q.ensureSessionLocked(sessionID)
	if _, done := entry.settled[occurrenceID]; done {
		return nil
	}
	entry.reserved[occurrenceID] = bytes
	return nil
}

// ReleaseHold implements Quota.
func (q *SessionQuota) ReleaseHold(sessionID, occurrenceID string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	if entry := q.sessions[sessionID]; entry != nil {
		delete(entry.reserved, occurrenceID)
	}
	q.mu.Unlock()
}

// Settle implements Quota with idempotent per-occurrence deduplication.
func (q *SessionQuota) Settle(ctx context.Context, sessionID, occurrenceID string, finalBytes int64) error {
	if q == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if finalBytes < 0 {
		finalBytes = 0
	}
	q.mu.Lock()
	entry := q.ensureSessionLocked(sessionID)
	if _, done := entry.settled[occurrenceID]; done {
		q.mu.Unlock()
		return nil
	}
	delete(entry.reserved, occurrenceID)
	entry.settled[occurrenceID] = finalBytes
	entry.used += finalBytes
	entry.epoch++
	q.mu.Unlock()
	return nil
}

// ForgetSession removes quota accounting for a cleaned-up session without
// retaining a per-session tombstone.
func (q *SessionQuota) ForgetSession(sessionID string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	delete(q.sessions, sessionID)
	q.mu.Unlock()
}
