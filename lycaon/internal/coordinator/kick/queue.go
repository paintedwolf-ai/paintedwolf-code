package kick

import (
	"sync"
	"sync/atomic"
)

type kickQueueItem struct {
	lease  uint64
	kickID string
	// subject names the fact a per-subject kick reports (a job, leg, scan, or
	// process); kicks for different subjects queue separately.
	subject   string
	latestKey string
	nudge     string
	deferred  bool
	eager     bool
	eagerData map[string]string
	meta      kickMeta
	batchSeq  int
	hasSeq    bool
	// undelivered marks a kick whose delivery failed: it stays queued for the
	// next turn, and its presentation may be taken over.
	undelivered bool
}

type sessionKickQueue struct {
	mu     sync.Mutex
	staged *kickQueueItem
	items  []kickQueueItem
	// released reports a carried presentation claim that ended undelivered.
	released func()
}

// MaxQueuedGuidance bounds one session's queued kicks; the oldest is evicted.
const MaxQueuedGuidance = 32

func (q *sessionKickQueue) push(item kickQueueItem) {
	if item.kickID == "" {
		return
	}
	if !item.deferred && item.nudge == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pushLocked(item)
}

func (q *sessionKickQueue) pushLatest(item kickQueueItem, leases *atomic.Uint64) {
	if item.kickID == "" || item.latestKey == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	item.lease = leases.Add(1)
	if q.staged != nil && q.staged.latestKey == item.latestKey {
		q.staged = &item
		return
	}
	kept := q.items[:0]
	for _, existing := range q.items {
		if existing.latestKey != item.latestKey {
			kept = append(kept, existing)
		}
	}
	q.items = kept
	q.pushLocked(item)
}

// covers reports whether a queued kick already carries other's guidance: the
// same kick about the same subject, or the same kick with no subject, which
// reports every subject at once.
func (item kickQueueItem) covers(other kickQueueItem) bool {
	return item.kickID == other.kickID && (item.subject == other.subject || item.subject == "")
}

func (q *sessionKickQueue) pushLocked(item kickQueueItem) {
	if q.staged != nil && q.staged.covers(item) {
		// A turn may be rendering the staged kick, so it is replaced, not edited.
		merged := *q.staged
		q.mergeLocked(&merged, item)
		q.staged = &merged
		return
	}
	for i := range q.items {
		if q.items[i].covers(item) {
			q.mergeLocked(&q.items[i], item)
			return
		}
	}
	if len(q.items) >= MaxQueuedGuidance {
		q.releaseLocked(q.items[0])
		q.items = q.items[1:]
	}
	q.items = append(q.items, item)
}

func (q *sessionKickQueue) peek() (kickQueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil {
		return *q.staged, true
	}
	if len(q.items) == 0 {
		return kickQueueItem{}, false
	}
	return q.items[0], true
}

func (q *sessionKickQueue) has(kickID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil && q.staged.kickID == kickID {
		return true
	}
	for _, item := range q.items {
		if item.kickID == kickID {
			return true
		}
	}
	return false
}

const processFinishedKickID = "coordinator-process-finished"

// clear withdraws every kick but a process exit, which outlives the turn.
func (q *sessionKickQueue) clear() []kickQueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil && q.staged.kickID == processFinishedKickID {
		item := *q.staged
		item.lease = 0
		q.items = append([]kickQueueItem{item}, q.items...)
		q.staged = nil
	}
	return q.dropLocked(func(item kickQueueItem) bool { return item.kickID != processFinishedKickID })
}

func (q *sessionKickQueue) dropKickID(kickID string) []kickQueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropLocked(func(item kickQueueItem) bool { return item.kickID == kickID })
}

func (q *sessionKickQueue) dropKickSubject(kickID, subject string) []kickQueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropLocked(func(item kickQueueItem) bool { return item.kickID == kickID && item.subject == subject })
}

func (q *sessionKickQueue) dropForBatchSeq(seq int) []kickQueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropLocked(func(item kickQueueItem) bool { return item.hasSeq && item.batchSeq == seq })
}

func (q *sessionKickQueue) dropBeforeBatchSeq(liveSeq int) []kickQueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.dropLocked(func(item kickQueueItem) bool {
		return item.hasSeq && item.batchSeq > 0 && item.batchSeq < liveSeq
	})
}

// dropLocked withdraws the kicks that match and returns them.
func (q *sessionKickQueue) dropLocked(match func(kickQueueItem) bool) []kickQueueItem {
	var dropped []kickQueueItem
	if q.staged != nil && match(*q.staged) {
		dropped = append(dropped, *q.staged)
		q.staged = nil
	}
	kept := q.items[:0]
	for _, item := range q.items {
		if match(item) {
			dropped = append(dropped, item)
			continue
		}
		kept = append(kept, item)
	}
	q.items = kept
	return dropped
}

func (k *KickEngine) sessionKickQueue(sessionID string) *sessionKickQueue {
	if v, ok := k.kickQueues.Load(sessionID); ok {
		return v.(*sessionKickQueue)
	}
	q := &sessionKickQueue{released: k.ReleasePresentation}
	actual, _ := k.kickQueues.LoadOrStore(sessionID, q)
	return actual.(*sessionKickQueue)
}

func (item kickQueueItem) observed() bool {
	return item.meta.observation != nil && item.meta.observation.Observed()
}

// KickSkip reports queued guidance whose live obligation has cleared.
type KickSkip func(kickID, subject string) bool

// cleared reports a kick whose fact was observed or whose obligation ended.
func (item kickQueueItem) cleared(skip KickSkip) bool {
	return item.observed() || (skip != nil && skip(item.kickID, item.subject))
}

// stage picks the kick the turn delivers next and returns those it withdrew.
func (q *sessionKickQueue) stage(skip KickSkip, leases *atomic.Uint64) (string, []kickQueueItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var dropped []kickQueueItem
	if q.staged != nil {
		if !q.staged.cleared(skip) {
			return q.staged.kickID, nil
		}
		dropped = append(dropped, *q.staged)
		q.staged = nil
	}
	for len(q.items) > 0 {
		item := q.items[0]
		q.items = q.items[1:]
		if item.cleared(skip) {
			dropped = append(dropped, item)
			continue
		}
		item.lease = leases.Add(1)
		q.staged = &item
		return item.kickID, dropped
	}
	return "", dropped
}

// prune withdraws skipped kicks and lists the rest in delivery order.
func (q *sessionKickQueue) prune(skip KickSkip) ([]string, []kickQueueItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	dropped := q.dropLocked(func(item kickQueueItem) bool { return item.cleared(skip) })
	var ids []string
	if q.staged != nil {
		ids = append(ids, q.staged.kickID)
	}
	for _, item := range q.items {
		ids = append(ids, item.kickID)
	}
	return ids, dropped
}

func (q *sessionKickQueue) stageEager(item kickQueueItem, leases *atomic.Uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil {
		q.pushLocked(item)
		return
	}
	item.lease = leases.Add(1)
	q.staged = &item
}

func (q *sessionKickQueue) stagedItem() *kickQueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.staged
}

func (q *sessionKickQueue) dropStaged(item *kickQueueItem) []kickQueueItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != item {
		return nil
	}
	q.staged = nil
	return []kickQueueItem{*item}
}

func (q *sessionKickQueue) pendingClaim(lease uint64) (string, PresentationClaim) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil && q.staged.lease == lease {
		return q.staged.subject, q.staged.meta.presentationClaim
	}
	return "", PresentationClaim{}
}

func (q *sessionKickQueue) ack(lease uint64) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil && q.staged.lease == lease {
		subject := q.staged.subject
		if observation := q.staged.meta.observation; observation != nil {
			observation.Observe()
		}
		q.staged = nil
		return subject
	}
	return ""
}

// latest returns the kick held under latestKey, staged or queued.
func (q *sessionKickQueue) latest(latestKey string) (kickQueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil && q.staged.latestKey == latestKey {
		return *q.staged, true
	}
	for _, item := range q.items {
		if item.latestKey == latestKey {
			return item, true
		}
	}
	return kickQueueItem{}, false
}

// dropLatest removes the kick held under latestKey when it is still the one
// leased; a newer replacement stays.
func (q *sessionKickQueue) dropLatest(latestKey string, lease uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.staged != nil && q.staged.latestKey == latestKey && q.staged.lease == lease {
		q.staged = nil
		return
	}
	kept := q.items[:0]
	for _, item := range q.items {
		if item.latestKey == latestKey && item.lease == lease {
			continue
		}
		kept = append(kept, item)
	}
	q.items = kept
}
