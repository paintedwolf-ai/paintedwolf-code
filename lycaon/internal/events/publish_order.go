package events

import (
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
)

// publishOrder assigns the sequence clients use to order and deduplicate
// activity and model-call deliveries. The epoch names this publisher instance,
// so a host restart that resets the sequence also changes the epoch.
type publishOrder struct {
	once  sync.Once
	epoch string
	seq   atomic.Int64
}

func (o *publishOrder) next() (string, int64) {
	o.once.Do(o.start)
	return o.epoch, o.seq.Add(1)
}

// floor returns the epoch and the last sequence assigned.
func (o *publishOrder) floor() (string, int64) {
	o.once.Do(o.start)
	return o.epoch, o.seq.Load()
}

func (o *publishOrder) start() { o.epoch = uuid.NewString() }

// A late edge can only come from a producer still running when its id
// closed, so the memory covers the ids a session closes while such producers
// drain rather than its history: the newest maxClosedIDsPerSession ids for each
// of up to maxClosedIDSessions sessions. Sessions with live state are never
// evicted, so the session bound yields only to sessions that are live.
const (
	maxClosedIDsPerSession = 256
	maxClosedIDSessions    = 1024
)

// closedIDs remembers recently closed ids per session so a late edge cannot
// reopen them. Callers hold the lock guarding the stream it belongs to.
type closedIDs struct {
	sessions map[string]*closedIDRing
}

type closedIDRing struct {
	order []string
	set   map[string]struct{}
}

func (c *closedIDs) has(sessionID, id string) bool {
	ring := c.sessions[sessionID]
	if ring == nil {
		return false
	}
	_, ok := ring.set[id]
	return ok
}

// add records id as closed; live reports sessions whose memory must be kept
// when the session bound is reached.
func (c *closedIDs) add(sessionID, id string, live func(sessionID string) bool) {
	if c.sessions == nil {
		c.sessions = make(map[string]*closedIDRing)
	}
	ring := c.sessions[sessionID]
	if ring == nil {
		c.evictIdle(sessionID, live)
		ring = &closedIDRing{set: make(map[string]struct{})}
		c.sessions[sessionID] = ring
	}
	// Duplicate terminal edges are a no-op so capacity cannot be emptied.
	if _, exists := ring.set[id]; exists {
		return
	}
	if len(ring.order) >= maxClosedIDsPerSession {
		delete(ring.set, ring.order[0])
		ring.order = ring.order[1:]
	}
	ring.order = append(ring.order, id)
	ring.set[id] = struct{}{}
}

func (c *closedIDs) evictIdle(opening string, live func(string) bool) {
	for sid := range c.sessions {
		if len(c.sessions) < maxClosedIDSessions {
			return
		}
		if sid != opening && !live(sid) {
			delete(c.sessions, sid)
		}
	}
}
