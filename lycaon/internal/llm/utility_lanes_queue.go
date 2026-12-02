package llm

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// OverlayLaneWait bounds opportunistic utility admission.
const OverlayLaneWait = 10 * time.Second
const backgroundIdleWait = 30 * time.Second

type utilityLanes struct {
	mu          sync.Mutex
	lanes       map[string]*singleLane
	overlayWait time.Duration
}

type singleLane struct {
	active            int
	limit             int
	generation        uint64
	background        map[uint64]context.CancelFunc
	backgroundReady   time.Time
	foregroundWaiting int
	foregroundQueue   []*laneWaiter
	backgroundQueue   []*laneWaiter
}

type laneWaiter struct {
	request  laneRequest
	queued   bool
	notified bool
	ready    chan struct{}
}

func (w *laneWaiter) signalLocked() {
	if !w.notified {
		w.notified = true
		close(w.ready)
	}
}

func newUtilityLanes() *utilityLanes {
	return &utilityLanes{lanes: make(map[string]*singleLane)}
}

func (l *utilityLanes) overlayWaitOrDefault() time.Duration {
	if l != nil && l.overlayWait > 0 {
		return l.overlayWait
	}
	return OverlayLaneWait
}

func (l *utilityLanes) acquire(ctx context.Context, providerID string, singleFlight bool, class UtilityClass) (context.Context, func(), error) {
	wait := ctx
	if class == UtilityClassOverlay {
		var cancel context.CancelFunc
		wait, cancel = context.WithTimeout(ctx, l.overlayWaitOrDefault())
		defer cancel()
	}
	work := ctx
	var request laneRequest
	if class.urgency() == modelcall.UrgencyBackground {
		work, request.preempt = context.WithCancel(ctx)
		request.waitForIdle = class != UtilityClassOverlay
	}
	release, err := l.admit(wait, providerID, singleFlight, request)
	if err != nil {
		if request.preempt != nil {
			request.preempt()
		}
		if ctx.Err() == nil && class == UtilityClassOverlay {
			err = ErrLiteBusy
		}
		return nil, nil, err
	}
	if request.preempt == nil {
		return work, release, nil
	}
	return work, func() { request.preempt(); release() }, nil
}

type laneRequest struct {
	foreground  bool
	preempt     context.CancelFunc
	waitForIdle bool
}

func (l *utilityLanes) acquireForeground(ctx context.Context, providerID string, singleFlight bool) (func(), error) {
	return l.admit(ctx, providerID, singleFlight, laneRequest{foreground: true})
}

func (l *utilityLanes) admit(ctx context.Context, providerID string, singleFlight bool, request laneRequest) (func(), error) {
	release, _, _, err := l.admitWithRevalidate(ctx, providerID, singleFlight, request, nil, nil)
	return release, err
}

func (l *utilityLanes) laneLocked(providerID string) *singleLane {
	lane := l.lanes[providerID]
	if lane == nil {
		lane = &singleLane{}
		l.lanes[providerID] = lane
	}
	return lane
}

func preemptBackgroundLocked(ctx context.Context, lane *singleLane, mayPreempt bool) {
	if !mayPreempt || ctx.Err() != nil || lane.active < max(lane.limit, 1) {
		return
	}
	for _, cancel := range lane.background {
		if cancel == nil {
			return
		}
	}
	for id, cancel := range lane.background {
		if lane.limit > 1 {
			// Network work retains capacity until its upstream stream actually drains.
			lane.background[id] = nil
		} else {
			delete(lane.background, id)
			lane.active--
		}
		cancel()
		break
	}
}

func wakeNextLocked(lane *singleLane) {
	if lane.active >= max(1, lane.limit) {
		return
	}
	if len(lane.foregroundQueue) > 0 {
		lane.foregroundQueue[0].signalLocked()
		return
	}
	if next := nextUtilityWaiter(lane); next != nil {
		next.signalLocked()
	}
}

// Requested calls can displace background work. During the post-turn idle
// window, an overlay can run before a title or summary becomes eligible.
func nextUtilityWaiter(lane *singleLane) *laneWaiter {
	var eligible *laneWaiter
	idle := !time.Now().Before(lane.backgroundReady)
	for _, w := range lane.backgroundQueue {
		if w.request.preempt == nil {
			return w
		}
		if eligible == nil && (idle || !w.request.waitForIdle) {
			eligible = w
		}
	}
	if eligible != nil {
		return eligible
	}
	if len(lane.backgroundQueue) > 0 {
		return lane.backgroundQueue[0]
	}
	return nil
}

func enqueueWaiterLocked(lane *singleLane, w *laneWaiter) {
	if w.queued {
		return
	}
	w.queued = true
	w.notified = false
	w.ready = make(chan struct{})
	if w.request.foreground {
		lane.foregroundWaiting++
		lane.foregroundQueue = append(lane.foregroundQueue, w)
	} else {
		lane.backgroundQueue = append(lane.backgroundQueue, w)
	}
	wakeNextLocked(lane)
}

func detachWaiterLocked(lane *singleLane, w *laneWaiter) {
	if !w.queued {
		return
	}
	w.queued = false
	if w.request.foreground {
		lane.foregroundWaiting--
		lane.foregroundQueue = slices.DeleteFunc(lane.foregroundQueue, func(cur *laneWaiter) bool { return cur == w })
	} else {
		lane.backgroundQueue = slices.DeleteFunc(lane.backgroundQueue, func(cur *laneWaiter) bool { return cur == w })
	}
}

func removeWaiterLocked(lane *singleLane, w *laneWaiter) {
	detachWaiterLocked(lane, w)
	wakeNextLocked(lane)
}

func (l *utilityLanes) tryClaimLocked(lane *singleLane, request laneRequest, waiter *laneWaiter) (func(), bool, time.Duration) {
	if lane.active >= max(1, lane.limit) {
		return nil, false, 0
	}
	if request.foreground {
		if waiter == nil {
			if len(lane.foregroundQueue) > 0 {
				return nil, false, 0
			}
		} else if len(lane.foregroundQueue) == 0 || lane.foregroundQueue[0] != waiter {
			return nil, false, 0
		}
	} else {
		if lane.foregroundWaiting > 0 || len(lane.foregroundQueue) > 0 {
			return nil, false, 0
		}
		if waiter == nil {
			if len(lane.backgroundQueue) > 0 {
				return nil, false, 0
			}
		} else if nextUtilityWaiter(lane) != waiter {
			return nil, false, 0
		}
		if request.waitForIdle {
			if idle := time.Until(lane.backgroundReady); idle > 0 {
				return nil, false, idle
			}
		}
	}
	if waiter != nil {
		detachWaiterLocked(lane, waiter)
	}
	lane.active++
	lane.generation++
	generation := lane.generation
	if request.preempt != nil {
		if lane.background == nil {
			lane.background = make(map[uint64]context.CancelFunc)
		}
		lane.background[generation] = request.preempt
	}
	wakeNextLocked(lane)
	var once sync.Once
	release := func() {
		once.Do(func() {
			l.mu.Lock()
			_, held := lane.background[generation]
			if request.preempt == nil || held {
				delete(lane.background, generation)
				lane.active--
				if request.foreground {
					lane.backgroundReady = time.Now().Add(backgroundIdleWait)
				}
				wakeNextLocked(lane)
			}
			l.mu.Unlock()
		})
	}
	return release, true, 0
}

// admitWithRevalidate claims immediately when uncontended; on contention it waits
// on a fair readiness signal without holding capacity, revalidates, and re-screens
// outside capacity when freshness cannot be proved. A first recheck at the head
// never waits on a non-current credential index: it leaves the queue once to
// rescreen outside capacity, and waits in place if the index is still not current
// on a later turn at the head.
func (l *utilityLanes) admitWithRevalidate(
	ctx context.Context,
	providerID string,
	singleFlight bool,
	request laneRequest,
	checkFresh func(allowWait bool) BasisFreshness,
	rescreen func() error,
) (release func(), waited, rescreened bool, err error) {
	if l == nil || !singleFlight || providerID == "" {
		return func() {}, false, false, nil
	}
	steppedAsideForWait := false
	for {
		l.mu.Lock()
		if err := ctx.Err(); err != nil {
			l.mu.Unlock()
			return nil, waited, rescreened, err
		}
		lane := l.laneLocked(providerID)
		preemptBackgroundLocked(ctx, lane, request.preempt == nil)
		release, claimed, idleWait := l.tryClaimLocked(lane, request, nil)
		if claimed {
			l.mu.Unlock()
			return release, waited, rescreened, nil
		}
		waiter := &laneWaiter{request: request}
		enqueueWaiterLocked(lane, waiter)
		ready := waiter.ready
		l.mu.Unlock()
		modelcall.ReleaseResidentPreparation(ctx)
		waited = true

		for {
			var idleCh <-chan time.Time
			var timer *time.Timer
			if idleWait > 0 {
				timer = time.NewTimer(idleWait)
				idleCh = timer.C
			}
			select {
			case <-ready:
			case <-idleCh:
			case <-ctx.Done():
				if timer != nil {
					timer.Stop()
				}
				l.mu.Lock()
				removeWaiterLocked(lane, waiter)
				l.mu.Unlock()
				return nil, waited, rescreened, ctx.Err()
			}
			if timer != nil {
				timer.Stop()
			}

			if checkFresh != nil {
				freshness := checkFresh(steppedAsideForWait)
				if freshness == BasisWouldWait {
					steppedAsideForWait = true
				}
				if freshness != BasisUnchanged {
					l.mu.Lock()
					removeWaiterLocked(lane, waiter)
					l.mu.Unlock()
					rescreened = true
					if rescreen != nil {
						if err := rescreen(); err != nil {
							return nil, waited, rescreened, err
						}
					}
					break
				}
			}

			l.mu.Lock()
			if err := ctx.Err(); err != nil {
				removeWaiterLocked(lane, waiter)
				l.mu.Unlock()
				return nil, waited, rescreened, err
			}
			if waiter.notified {
				waiter.ready = make(chan struct{})
				waiter.notified = false
			}
			preemptBackgroundLocked(ctx, lane, request.preempt == nil)
			release, claimed, idleWait = l.tryClaimLocked(lane, request, waiter)
			ready = waiter.ready
			l.mu.Unlock()
			if claimed {
				return release, waited, rescreened, nil
			}
		}
	}
}
