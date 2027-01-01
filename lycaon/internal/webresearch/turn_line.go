package webresearch

import (
	"context"
	"slices"
	"sync/atomic"
	"time"
)

// turnKind orders a line. At a page host a page can answer the search, while
// an index file only leads to more pages. At a search provider a query goes
// before a shorter form of one that found nothing.
type turnKind int

const (
	turnForPage turnKind = iota
	turnForIndex
)

const (
	turnForQuery turnKind = iota
	turnForShorterQuery
)

// lineTurn is one request waiting to start.
type lineTurn struct {
	kind turnKind
	// search is nil for work outside a search.
	search  *searchStats
	recheck chan struct{}
}

// turnLine paces the starts of requests to one service. Its owner locks it.
type turnLine struct {
	queue    []*lineTurn
	interval time.Duration
	nextAt   time.Time
	// last is the search whose request started last.
	last *searchStats
}

// turnPlace is where a request stands in its line.
type turnPlace struct {
	ahead int
	// due is when the line lets the request start, and alone when it would if
	// its own search were the only one.
	due, alone time.Time
}

// behindOthers reports a request that other searches' requests hold back.
func (p turnPlace) behindOthers() bool { return p.due.After(p.alone) }

// recheckLocked lets every waiting request look at its place again.
func (l *turnLine) recheckLocked() {
	for _, turn := range l.queue {
		select {
		case turn.recheck <- struct{}{}:
		default:
		}
	}
}

func (l *turnLine) joinLocked(search *searchStats, kind turnKind) *lineTurn {
	turn := &lineTurn{kind: kind, search: search, recheck: make(chan struct{}, 1)}
	at := len(l.queue)
	if later := slices.IndexFunc(l.queue, func(other *lineTurn) bool { return other.kind > kind }); later >= 0 {
		at = later
	}
	l.queue = slices.Insert(l.queue, at, turn)
	l.recheckLocked()
	return turn
}

func (l *turnLine) leaveLocked(turn *lineTurn) {
	l.queue = slices.DeleteFunc(l.queue, func(other *lineTurn) bool { return other == turn })
	l.recheckLocked()
}

func (l *turnLine) placeLocked(turn *lineTurn, now time.Time) turnPlace {
	place := turnPlace{due: now, alone: now}
	if l.nextAt.After(now) {
		place.due = l.nextAt
		if l.last == turn.search {
			place.alone = l.nextAt
		}
	}
	own := 0
	for _, other := range l.queue {
		if other == turn {
			break
		}
		place.ahead++
		if other.search == turn.search {
			own++
		}
	}
	place.due = place.due.Add(time.Duration(place.ahead) * l.interval)
	place.alone = place.alone.Add(time.Duration(own) * l.interval)
	return place
}

func (l *turnLine) startLocked(turn *lineTurn, now time.Time) {
	l.nextAt = now.Add(l.interval)
	l.last = turn.search
}

// awaitTurn waits until the turn may have come: for wait, or for a change in
// the line when wait is not positive.
func awaitTurn(ctx context.Context, turn *lineTurn, wait time.Duration) {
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

// turnWaits counts the requests of one task that wait for their turn, so the
// clocks that cut slow sources do not run against a source not yet asked.
type turnWaits struct{ waiting atomic.Int32 }

type turnWaitsCtxKey struct{}

func withTurnWaits(ctx context.Context, waits *turnWaits) context.Context {
	return context.WithValue(ctx, turnWaitsCtxKey{}, waits)
}

func turnWaitsFrom(ctx context.Context) *turnWaits {
	waits, _ := ctx.Value(turnWaitsCtxKey{}).(*turnWaits)
	return waits
}

func (w *turnWaits) add(n int32) {
	if w != nil {
		w.waiting.Add(n)
	}
}

func (w *turnWaits) any() bool { return w != nil && w.waiting.Load() > 0 }

type searchDeadlineCtxKey struct{}

// withSearchDeadline says when the search ends. A source whose turn comes
// later is not asked.
func withSearchDeadline(ctx context.Context, at time.Time) context.Context {
	return context.WithValue(ctx, searchDeadlineCtxKey{}, at)
}

// turnDeadline is the latest start that still serves the search.
func turnDeadline(ctx context.Context) (time.Time, bool) {
	end, ended := ctx.Value(searchDeadlineCtxKey{}).(time.Time)
	if deadline, ok := ctx.Deadline(); ok && (!ended || deadline.Before(end)) {
		return deadline, true
	}
	return end, ended
}
