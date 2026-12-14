package scratchexport

import (
	"context"
	"fmt"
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
// cleans up reservations on failure or cancellation.
type Quota interface {
	// Available reports remaining scratch bytes available for sessionID.
	// Returning a negative value means quota is unbounded by this tracker.
	Available(ctx context.Context, sessionID string) (int64, error)
	// Reserve holds bytes for an in-flight export. Callers must call either
	// commit(finalBytes) on publication success or release() on failure/cancel.
	Reserve(ctx context.Context, sessionID string, bytes int64) (commit func(finalBytes int64), release func(), err error)
}

// SessionQuota is a thread-safe per-session byte quota tracker.
type SessionQuota struct {
	maxBytes int64

	mu       sync.Mutex
	used     map[string]int64
	reserved map[string]int64
}

// NewSessionQuota creates a per-session scratch quota capped at maxBytes.
func NewSessionQuota(maxBytes int64) *SessionQuota {
	if maxBytes < 0 {
		maxBytes = 0
	}
	return &SessionQuota{
		maxBytes: maxBytes,
		used:     make(map[string]int64),
		reserved: make(map[string]int64),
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
	return q.reserved[sessionID]
}

// Available implements Quota.
func (q *SessionQuota) Available(ctx context.Context, sessionID string) (int64, error) {
	if q == nil {
		return -1, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return 0, ctx.Err()
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	avail := q.maxBytes - q.used[sessionID] - q.reserved[sessionID]
	if avail < 0 {
		return 0, nil
	}
	return avail, nil
}

// Reserve implements Quota.
func (q *SessionQuota) Reserve(ctx context.Context, sessionID string, bytes int64) (func(int64), func(), error) {
	if q == nil {
		return func(int64) {}, func() {}, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	if bytes < 0 {
		return nil, nil, fmt.Errorf("%w: negative reservation %d", ErrQuotaExceeded, bytes)
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	avail := q.maxBytes - q.used[sessionID] - q.reserved[sessionID]
	if bytes > avail {
		return nil, nil, fmt.Errorf("%w: need %d bytes, %d available of %d", ErrQuotaExceeded, bytes, max(0, avail), q.maxBytes)
	}
	q.reserved[sessionID] += bytes

	var settled bool
	commit := func(finalBytes int64) {
		q.mu.Lock()
		defer q.mu.Unlock()
		if settled {
			return
		}
		settled = true
		q.reserved[sessionID] -= bytes
		if q.reserved[sessionID] < 0 {
			q.reserved[sessionID] = 0
		}
		if finalBytes > 0 {
			q.used[sessionID] += finalBytes
		}
	}
	release := func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		if settled {
			return
		}
		settled = true
		q.reserved[sessionID] -= bytes
		if q.reserved[sessionID] < 0 {
			q.reserved[sessionID] = 0
		}
	}
	return commit, release, nil
}

// ForgetSession removes quota accounting for a cleaned-up session.
func (q *SessionQuota) ForgetSession(sessionID string) {
	if q == nil {
		return
	}
	q.mu.Lock()
	delete(q.used, sessionID)
	delete(q.reserved, sessionID)
	q.mu.Unlock()
}
