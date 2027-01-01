package webresearch

import (
	"context"
	"slices"
	"sync"
	"time"
)

// turnKind orders a host's queue: a page can answer the search, an index file
// only leads to more pages.
type turnKind int

const (
	turnForPage turnKind = iota
	turnForIndex
)

// hostTurn is one request waiting to start.
type hostTurn struct {
	kind    turnKind
	recheck chan struct{}
}

// hostGate queues a host's requests, paces their starts and bounds how many run.
type hostGate struct {
	users int
	// readingRobots is held by the caller that fetches the host's robots.txt.
	readingRobots chan struct{}

	mu         sync.Mutex
	queue      []*hostTurn
	inFlight   int
	nextAt     time.Time
	interval   time.Duration
	coolUntil  time.Time
	strikes403 int
	touched    time.Time
}

// recheckLocked lets every waiting request look at its place again.
func (g *hostGate) recheckLocked() {
	for _, turn := range g.queue {
		select {
		case turn.recheck <- struct{}{}:
		default:
		}
	}
}

func (g *hostGate) joinLocked(kind turnKind) *hostTurn {
	turn := &hostTurn{kind: kind, recheck: make(chan struct{}, 1)}
	at := len(g.queue)
	if later := slices.IndexFunc(g.queue, func(other *hostTurn) bool { return other.kind > kind }); later >= 0 {
		at = later
	}
	g.queue = slices.Insert(g.queue, at, turn)
	g.recheckLocked()
	return turn
}

func (g *hostGate) leaveLocked(turn *hostTurn) {
	g.queue = slices.DeleteFunc(g.queue, func(other *hostTurn) bool { return other == turn })
	g.recheckLocked()
}

// waitLocked reports how long turn must wait before it looks again: zero when
// it may start, negative when only a change in the queue can help. A turn that
// cannot start before the caller's deadline is refused at once.
func (g *hostGate) waitLocked(ctx context.Context, turn *hostTurn) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	now := time.Now()
	if now.Before(g.coolUntil) {
		return 0, errHostCoolingDown
	}
	ahead := slices.Index(g.queue, turn)
	start := now
	if g.nextAt.After(now) {
		start = g.nextAt
	}
	if deadline, ok := ctx.Deadline(); ok && start.Add(time.Duration(ahead)*g.interval).After(deadline) {
		return 0, errHostBusy
	}
	if ahead > 0 || g.inFlight >= politeHostMaxInFlight {
		return -1, nil
	}
	return start.Sub(now), nil
}

// politeAcquire waits for the host's next paced start. The returned function
// ends the request.
func (crawler *Crawler) politeAcquire(ctx context.Context, host string, kind turnKind) (func(), error) {
	waitStart := time.Now()
	defer func() { statsFrom(ctx).addPoliteWait(time.Since(waitStart)) }()
	g, drop := crawler.retainGate(host)
	g.mu.Lock()
	defer g.mu.Unlock()
	turn := g.joinLocked(kind)
	defer g.leaveLocked(turn)
	for {
		wait, err := g.waitLocked(ctx, turn)
		if err != nil {
			drop()
			return nil, err
		}
		if wait == 0 {
			g.inFlight++
			g.nextAt = time.Now().Add(g.interval)
			return sync.OnceFunc(func() {
				g.mu.Lock()
				g.inFlight--
				g.recheckLocked()
				g.mu.Unlock()
				drop()
			}), nil
		}
		g.mu.Unlock()
		awaitTurn(ctx, turn, wait)
		g.mu.Lock()
	}
}

func awaitTurn(ctx context.Context, turn *hostTurn, wait time.Duration) {
	var due <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		due = timer.C
	}
	select {
	case <-turn.recheck:
	case <-due:
	case <-ctx.Done():
	}
}
