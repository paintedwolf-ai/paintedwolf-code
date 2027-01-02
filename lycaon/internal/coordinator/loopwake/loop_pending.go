package loopwake

import (
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

// wakeDedupKey deduplicates owed wakes by owner, run, job, outcome, and lease
// (never by worker name alone).
type wakeDedupKey struct {
	owner   string
	runID   string
	jobID   string
	attempt int
	outcome string
	leaseID string
	owed    bool
}

func (k wakeDedupKey) active() bool {
	return k.owed || k.jobID != "" || k.leaseID != ""
}

// pendingLoopWake preserves wake ordering across prompt execution.
type pendingLoopWake struct {
	queue                  *sessionNudgeQueue
	ticket                 *actionoutcome.Ticket
	wake                   anchor.ID
	seq                    uint64
	raisedAt               time.Time
	inform                 anchor.ID
	informHandled          bool
	legID                  string
	completingJobID        string
	env                    anchor.Envelope
	runID                  string
	entryID                int64
	leaseID                string
	postTurnDrain          bool
	settlementContinuation bool
	workflowRelease        bool
	budgeted               bool              // the wake has used its place in the workflow's budget
	receiptID              string            // the stored receipt that owes this wake's turn
	unbegun                int               // how often this wake's turn did not begin
	owed                   bool              // for the session's open result rows; one turn shows them all
	asksOwed               bool              // repeats a question about the open rows that could not be read
	endsWaitOnly           bool              // a delivered worker outcome that may end a wait but raises no turn
	recoveredWait          *awaitstore.Lease // a recovered wait on all workers whose state could not be read
	dedupKey               wakeDedupKey
}

type sessionNudgeQueue struct {
	mu           sync.Mutex
	nudges       []pendingLoopWake
	deferred     []pendingLoopWake
	held         []pendingLoopWake
	closed       api.WakeReason
	unread       unreadState
	continuation settlementContinuationState
}

func (n pendingLoopWake) alreadyPending(items []pendingLoopWake) bool {
	if !n.dedupKey.active() {
		return false
	}
	for _, existing := range items {
		if existing.dedupKey != n.dedupKey {
			continue
		}
		if n.seq > 0 && existing.seq == n.seq {
			n.ticket.QueuedRetry()
		} else {
			n.ticket.Record(api.WakeStateDropped, api.WakeReasonDuplicate, "", n.leaseID)
		}
		return true
	}
	return false
}

func (q *sessionNudgeQueue) push(n pendingLoopWake) {
	if n.wake == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.pushLocked(n)
}

func (q *sessionNudgeQueue) pushLocked(n pendingLoopWake) {
	if q.closed != "" {
		n.ticket.Record(api.WakeStateDropped, q.closed, "", "")
		return
	}
	// Sequence identity deduplicates retries and preserves their position.
	index := sort.Search(len(q.nudges), func(i int) bool { return q.nudges[i].seq >= n.seq })
	if n.seq > 0 && index < len(q.nudges) && q.nudges[index].seq == n.seq {
		n.ticket.QueuedRetry()
		return
	}
	if n.alreadyPending(q.nudges) {
		return
	}
	n.queue = q
	n.ticket.Record(api.WakeStateQueued, "", "", "")
	q.nudges = append(q.nudges, pendingLoopWake{})
	copy(q.nudges[index+1:], q.nudges[index:])
	q.nudges[index] = n
}

func (q *sessionNudgeQueue) close(reason api.WakeReason) {
	q.mu.Lock()
	q.unread.mu.Lock()
	q.closed = reason
	q.nudges = append(q.nudges, q.deferred...)
	q.nudges = append(q.nudges, q.held...)
	items := q.nudges
	q.nudges = nil
	q.deferred = nil
	q.held = nil
	q.unread.stopped = true
	q.unread.cancelReason = reason
	q.unread.waiting = false
	q.unread.expected = false
	q.unread.recheck = false
	retryItems := q.unread.pending
	q.unread.pending = nil
	q.unread.mu.Unlock()
	q.mu.Unlock()
	items = append(items, retryItems...)
	for _, n := range items {
		n.ticket.Record(api.WakeStateDropped, reason, "", "")
	}
}

func (q *sessionNudgeQueue) pop() (pendingLoopWake, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.nudges) == 0 {
		return pendingLoopWake{}, false
	}
	n := q.nudges[0]
	q.nudges = q.nudges[1:]
	return n, true
}

func (q *sessionNudgeQueue) hasWorkflowRelease() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, n := range q.nudges {
		if n.workflowRelease {
			return true
		}
	}
	return false
}

func (q *sessionNudgeQueue) popAdmissible(blocked bool) (pendingLoopWake, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !blocked {
		if len(q.nudges) == 0 {
			return pendingLoopWake{}, false
		}
		n := q.nudges[0]
		q.nudges = q.nudges[1:]
		return n, true
	}
	for i, n := range q.nudges {
		if n.workflowRelease {
			q.nudges = append(q.nudges[:i], q.nudges[i+1:]...)
			return n, true
		}
	}
	return pendingLoopWake{}, false
}

func (q *sessionNudgeQueue) peek() (pendingLoopWake, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.nudges) == 0 {
		return pendingLoopWake{}, false
	}
	return q.nudges[0], true
}

func (q *sessionNudgeQueue) deferWorker(d pendingLoopWake) {
	if d.wake == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed != "" {
		d.ticket.Record(api.WakeStateDropped, q.closed, "", "")
		return
	}
	if d.alreadyPending(q.deferred) {
		return
	}
	d.queue = q
	d.ticket.Record(api.WakeStateDeferred, api.WakeReasonWorkerCycle, "", "")
	q.deferred = append(q.deferred, d)
}

// holdForRelease preserves an owed wake behind a genuine human/approval/host
// hold without waking or replacing that hold. Deduplicated by owner, run, job,
// outcome, and lease.
func (q *sessionNudgeQueue) holdForRelease(d pendingLoopWake, holdReason api.WakeReason) {
	if d.wake == "" {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed != "" {
		d.ticket.Record(api.WakeStateDropped, q.closed, "", "")
		return
	}
	if d.alreadyPending(q.held) {
		return
	}
	d.ticket.Record(api.WakeStateHeld, holdReason, "", d.leaseID)
	// The initial ticket reached its terminal Held state; clear it so a later
	// hold release mints a fresh ticket and close() never double-terminates it.
	d.ticket = nil
	d.queue = q
	q.held = append(q.held, d)
}

// Move continuations straight to the ready queue so settlement cannot observe a gap.
func (q *sessionNudgeQueue) release(batch *[]pendingLoopWake, reissue func(*pendingLoopWake)) ([]pendingLoopWake, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	items := *batch
	*batch = nil
	others := items[:0]
	queued := false
	for _, item := range items {
		if reissue != nil {
			reissue(&item)
		}
		if item.settlementContinuation {
			q.pushLocked(item)
			queued = true
		} else {
			others = append(others, item)
		}
	}
	return others, queued
}

func (q *sessionNudgeQueue) hasPendingLocked() bool {
	if len(q.nudges) != 0 || len(q.deferred) != 0 {
		return true
	}
	for _, wake := range q.held {
		if wake.settlementContinuation {
			return true
		}
	}
	return false
}

func (q *sessionNudgeQueue) hasHeld() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.held) > 0
}

// removeRunningWorkerWakesForJob drops a terminal job's deferred wakes about it running.
func (q *sessionNudgeQueue) removeRunningWorkerWakesForJob(jobID string) bool {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	kept := q.deferred[:0:0]
	found := false
	for _, it := range q.deferred {
		if anchor.AboutRunningWorker(it.wake) && strings.TrimSpace(it.legID) == jobID {
			it.ticket.Record(api.WakeStateDropped, api.WakeReasonJobTerminal, "", "")
			found = true
			continue
		}
		kept = append(kept, it)
	}
	q.deferred = kept
	return found
}

func (q *sessionNudgeQueue) hasDeferred() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.deferred) > 0
}
