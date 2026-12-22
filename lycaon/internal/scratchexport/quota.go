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
	scratchRoot = strings.TrimSpace(scratchRoot)
	if scratchRoot == "" {
		return 0, nil
	}
	var total int64
	err := filepath.WalkDir(scratchRoot, func(path string, d fs.DirEntry, walkErr error) error {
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

// SessionQuota is a thread-safe per-session byte quota tracker with idempotent
// per-occurrence settlement and optional live disk-usage reconciliation.
type SessionQuota struct {
	maxBytes int64
	diskUsed func(ctx context.Context, sessionID string) (int64, bool)

	mu       sync.Mutex
	used     map[string]int64
	reserved map[string]map[string]int64
	settled  map[string]map[string]int64
}

// NewSessionQuota creates a per-session scratch quota capped at maxBytes.
func NewSessionQuota(maxBytes int64) *SessionQuota {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &SessionQuota{
		maxBytes: maxBytes,
		used:     make(map[string]int64),
		reserved: make(map[string]map[string]int64),
		settled:  make(map[string]map[string]int64),
	}
}

// SetDiskUsageFunc installs a live occupied-bytes reader for session scratch
// directories so existing files, deletions, clears, and restarts are reflected
// accurately without resetting live charges or leaking deleted bytes.
func (q *SessionQuota) SetDiskUsageFunc(fn func(ctx context.Context, sessionID string) (int64, bool)) {
	if q == nil {
		return
	}
	q.mu.Lock()
	q.diskUsed = fn
	q.mu.Unlock()
}

func (q *SessionQuota) refreshDiskUsed(ctx context.Context, sessionID string) {
	q.mu.Lock()
	fn := q.diskUsed
	q.mu.Unlock()
	if fn == nil {
		return
	}
	if bytes, ok := fn(ctx, sessionID); ok {
		if bytes < 0 {
			bytes = 0
		}
		q.mu.Lock()
		q.used[sessionID] = bytes
		q.mu.Unlock()
	}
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
	q.used[sessionID] = bytes
	q.mu.Unlock()
}

// Used returns committed bytes for sessionID.
func (q *SessionQuota) Used(sessionID string) int64 {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used[sessionID]
}

// Reserved returns in-flight reserved bytes for sessionID.
func (q *SessionQuota) Reserved(sessionID string) int64 {
	if q == nil {
		return 0
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.reservedSumLocked(sessionID)
}

func (q *SessionQuota) reservedSumLocked(sessionID string) int64 {
	var total int64
	for _, n := range q.reserved[sessionID] {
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
	q.refreshDiskUsed(ctx, sessionID)
	q.mu.Lock()
	defer q.mu.Unlock()
	avail := q.maxBytes - q.used[sessionID] - q.reservedSumLocked(sessionID)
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
	q.refreshDiskUsed(ctx, sessionID)
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, done := q.settled[sessionID][occurrenceID]; done {
		return func() {}, nil
	}
	existing := q.reserved[sessionID][occurrenceID]
	delta := bytes - existing
	avail := q.maxBytes - q.used[sessionID] - q.reservedSumLocked(sessionID)
	if delta > avail {
		return nil, fmt.Errorf("%w: need %d bytes, %d available of %d", ErrQuotaExceeded, bytes, max(0, avail), q.maxBytes)
	}
	if q.reserved[sessionID] == nil {
		q.reserved[sessionID] = make(map[string]int64)
	}
	q.reserved[sessionID][occurrenceID] = bytes

	release := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if _, done := q.settled[sessionID][occurrenceID]; done {
			return
		}
		delete(q.reserved[sessionID], occurrenceID)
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
	if _, done := q.settled[sessionID][occurrenceID]; done {
		return nil
	}
	if q.reserved[sessionID] == nil {
		q.reserved[sessionID] = make(map[string]int64)
	}
	q.reserved[sessionID][occurrenceID] = bytes
	return nil
}

// ReleaseHold implements Quota.
func (q *SessionQuota) ReleaseHold(sessionID, occurrenceID string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	delete(q.reserved[sessionID], occurrenceID)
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
	if _, done := q.settled[sessionID][occurrenceID]; done {
		q.mu.Unlock()
		return nil
	}
	delete(q.reserved[sessionID], occurrenceID)
	if q.settled[sessionID] == nil {
		q.settled[sessionID] = make(map[string]int64)
	}
	q.settled[sessionID][occurrenceID] = finalBytes
	hasDisk := q.diskUsed != nil
	if !hasDisk {
		q.used[sessionID] += finalBytes
	}
	q.mu.Unlock()
	if hasDisk {
		q.refreshDiskUsed(ctx, sessionID)
	}
	return nil
}

// ForgetSession removes quota accounting for a cleaned-up session.
func (q *SessionQuota) ForgetSession(sessionID string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	delete(q.used, sessionID)
	delete(q.reserved, sessionID)
	delete(q.settled, sessionID)
	q.mu.Unlock()
}
