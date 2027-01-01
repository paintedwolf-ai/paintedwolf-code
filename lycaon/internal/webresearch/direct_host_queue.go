package webresearch

import (
	"context"
	"sync"
	"time"
)

// hostGate lines up a host's requests, paces their starts and bounds how many
// run.
type hostGate struct {
	users int
	// readingRobots is held by the caller that fetches the host's robots.txt.
	readingRobots chan struct{}

	mu sync.Mutex
	turnLine
	inFlight int
	// running counts the requests in flight of each search.
	running    map[*searchStats]int
	coolUntil  time.Time
	strikes403 int
	touched    time.Time
}

// waitLocked reports how long turn must wait before it looks again: zero when
// it may start, negative when only a change in the line can help. It also
// reports whether other searches' requests hold it back. A turn that the
// search's own requests push past the caller's time of work, or that comes
// after the caller's deadline, is refused at once.
func (g *hostGate) waitLocked(ctx context.Context, turn *lineTurn) (time.Duration, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	now := time.Now()
	if now.Before(g.coolUntil) {
		return 0, false, errHostCoolingDown
	}
	place := g.placeLocked(turn, now)
	if workTimeFrom(ctx) != nil {
		if left, _ := workLeft(ctx); place.alone.After(now.Add(left)) {
			return 0, false, errHostBusy
		}
	}
	if deadline, ok := ctx.Deadline(); ok && place.due.After(deadline) {
		return 0, false, errHostBusy
	}
	full := g.inFlight >= politeHostMaxInFlight
	others := place.behindOthers() || full && g.running[turn.search] < politeHostMaxInFlight
	if place.ahead > 0 || full {
		return -1, others, nil
	}
	return place.due.Sub(now), others, nil
}

// politeAcquire waits for the host's next paced start. The returned function
// ends the request.
func (crawler *Crawler) politeAcquire(ctx context.Context, host string, kind turnKind) (func(), error) {
	waitStart := time.Now()
	search := statsFrom(ctx)
	defer func() { search.addPoliteWait(time.Since(waitStart)) }()
	g, drop := crawler.retainGate(host)
	g.mu.Lock()
	defer g.mu.Unlock()
	turn := g.joinLocked(search, kind)
	defer g.leaveLocked(turn)
	work := workTimeFrom(ctx)
	var resume func()
	defer func() { callIfSet(resume) }()
	for {
		wait, others, err := g.waitLocked(ctx, turn)
		if err != nil {
			drop()
			return nil, err
		}
		if wait == 0 {
			g.inFlight++
			g.running[search]++
			g.startLocked(turn, time.Now())
			return sync.OnceFunc(func() {
				g.mu.Lock()
				g.inFlight--
				if g.running[search]--; g.running[search] == 0 {
					delete(g.running, search)
				}
				g.recheckLocked()
				g.mu.Unlock()
				drop()
			}), nil
		}
		switch {
		case others && resume == nil && work != nil:
			resume = work.hold()
		case !others && resume != nil:
			resume()
			resume = nil
		}
		g.mu.Unlock()
		awaitTurn(ctx, turn, wait)
		g.mu.Lock()
	}
}
