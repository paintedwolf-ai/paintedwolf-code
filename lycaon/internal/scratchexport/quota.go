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
	err  error
}

// SessionQuota is a thread-safe per-session byte quota tracker with idempotent
// per-occurrence settlement and optional live disk-usage reconciliation.
type SessionQuota struct {
	maxBytes int64
	diskUsed func(ctx context.Context, sessionID string) (int64, error)

	mu         sync.Mutex
	used       map[string]int64
	reserved   map[string]map[string]int64
	settled    map[string]map[string]int64
	epoch      map[string]uint64
	diskKnown  map[string]bool
	sessionGen map[string]uint64
	activeScan map[string]*quotaScan
}

// NewSessionQuota creates a per-session scratch quota capped at maxBytes.
func NewSessionQuota(maxBytes int64) *SessionQuota {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &SessionQuota{
		maxBytes:   maxBytes,
		used:       make(map[string]int64),
		reserved:   make(map[string]map[string]int64),
		settled:    make(map[string]map[string]int64),
		epoch:      make(map[string]uint64),
		diskKnown:  make(map[string]bool),
		sessionGen: make(map[string]uint64),
		activeScan: make(map[string]*quotaScan),
	}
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

func (q *SessionQuota) refreshDiskUsed(ctx context.Context, sessionID string) error {
	for attempt := 0; attempt < 2; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		q.mu.Lock()
		fn := q.diskUsed
		if fn == nil {
			q.mu.Unlock()
			return nil
		}
		if existing := q.activeScan[sessionID]; existing != nil {
			q.mu.Unlock()
			if ctx == nil {
				<-existing.done
			} else {
				select {
				case <-existing.done:
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			// If the leader failed only because its own context was cancelled
			// while our context is still live, retry once as leader.
			if existing.err != nil && (errors.Is(existing.err, context.Canceled) || errors.Is(existing.err, context.DeadlineExceeded)) && (ctx == nil || ctx.Err() == nil) {
				continue
			}
			return existing.err
		}
		scan := &quotaScan{done: make(chan struct{})}
		q.activeScan[sessionID] = scan
		startEpoch := q.epoch[sessionID]
		startGen := q.sessionGen[sessionID]
		wasKnown := q.diskKnown[sessionID]
		q.mu.Unlock()

		bytes, err := fn(ctx, sessionID)

		q.mu.Lock()
		delete(q.activeScan, sessionID)
		disposed := q.sessionGen[sessionID] != startGen
		retryCold := false
		if err == nil && !disposed {
			if bytes < 0 {
				bytes = 0
			}
			if q.epoch[sessionID] == startEpoch {
				// No local mutation occurred during the scan: snapshot is fresh.
				q.used[sessionID] = bytes
				q.diskKnown[sessionID] = true
				q.epoch[sessionID]++
			} else if !wasKnown && attempt == 0 {
				// Cold-start scan raced with a concurrent Settle/SetUsed: retry once
				// for a coherent post-mutation snapshot without overwriting newer usage.
				retryCold = true
			} else if bytes > q.used[sessionID] {
				// Stale snapshot after a concurrent Settle: never lower newer usage.
				q.used[sessionID] = bytes
				q.diskKnown[sessionID] = true
			}
		}
		scan.err = err
		close(scan.done)
		q.mu.Unlock()

		if retryCold {
			continue
		}
		return err
	}
	return nil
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
	q.epoch[sessionID]++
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
	if err := q.refreshDiskUsed(ctx, sessionID); err != nil {
		return 0, err
	}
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
	if err := q.refreshDiskUsed(ctx, sessionID); err != nil {
		return nil, err
	}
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
	q.used[sessionID] += finalBytes
	q.epoch[sessionID]++
	q.mu.Unlock()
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
	delete(q.epoch, sessionID)
	delete(q.diskKnown, sessionID)
	q.sessionGen[sessionID]++
	q.mu.Unlock()
}
