package sourceapi

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourcefeed"
)

func (s *Trees) watchTreeView(view *sourceView, p *project.Project) {
	refresher := &treeRefresher{background: s.background, ctx: view.ctx, wake: make(chan struct{}, 1), quiet: 750 * time.Millisecond, maximum: 5 * time.Second,
		refresh: func() {
			view.mu.Lock()
			if view.navigation.treeIntent.Review != nil {
				view.reviewing.reviewDirty = true
			}
			view.mu.Unlock()
			s.refreshTreeReview(view)
		}}
	places := &treeRefresher{background: s.background, ctx: view.ctx, wake: make(chan struct{}, 1), quiet: 250 * time.Millisecond, maximum: time.Second,
		refresh: func() { s.refreshTreeChat(view.ctx, view) }}
	unsubscribe := sourcefeed.Subscribe(p.ID, p.WorkspaceID(), func(notice sourcefeed.Notice) {
		if len(view.outsideLocations()) > 0 {
			s.background.Go(view.ctx, func(_ context.Context) { s.refreshChatLocations(view, p.Outside.ID, notice.Changed) })
		}
		// Work outside the project can add a place, remove one or put another folder at its path.
		if len(notice.Changed) == 0 || slices.ContainsFunc(notice.Changed, func(changed sourcefeed.Address) bool { return changed.RootID == p.Outside.ID }) {
			places.notify()
		}
		if !notice.FileWritesOnly {
			refresher.notify()
		}
	})
	// The feed's observer list is process-wide; the view ends its subscription,
	// and so does the server's shutdown, so a retained view never pins the host.
	context.AfterFunc(view.ctx, unsubscribe)
	context.AfterFunc(s.background.Context(), unsubscribe)
	s.background.Go(view.ctx, func(ctx context.Context) { s.Watch.ensureWorkspaceWatch(ctx, p) })
}

// treeRefresher refreshes a tree view once per quiet burst of changes. Each
// burst is tracked background work, so draining the background covers it.
type treeRefresher struct {
	background     *taskgroup.Group
	ctx            context.Context
	wake           chan struct{}
	quiet, maximum time.Duration
	refresh        func()

	mu         sync.Mutex
	refreshing bool
}

func (r *treeRefresher) notify() {
	// The wake is sent before the check, so a finishing burst sees it.
	select {
	case r.wake <- struct{}{}:
	default:
	}
	r.mu.Lock()
	start := !r.refreshing
	r.refreshing = true
	r.mu.Unlock()
	if start {
		r.background.Go(r.ctx, r.run)
	}
}

func (r *treeRefresher) run(ctx context.Context) {
	// Tracked work outlives its parent's cancellation; the view's end stops it.
	ctx, stop := untilViewEnds(ctx, r.ctx, context.Canceled)
	defer stop()
	for {
		select {
		case <-r.wake:
		default:
		}
		if !waitTreeReviewQuiet(ctx, r.wake, r.quiet, r.maximum) || ctx.Err() != nil {
			r.mu.Lock()
			r.refreshing = false
			r.mu.Unlock()
			return
		}
		r.refresh()
		r.mu.Lock()
		select {
		case <-r.wake:
			r.mu.Unlock()
			continue
		default:
		}
		r.refreshing = false
		r.mu.Unlock()
		return
	}
}

// Structural bursts share one ledger refresh; continuous work still converges.
func waitTreeReviewQuiet(ctx context.Context, wake <-chan struct{}, quiet, maximum time.Duration) bool {
	settled, deadline := time.NewTimer(quiet), time.NewTimer(maximum)
	defer settled.Stop()
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return true
		case <-settled.C:
			return true
		case <-wake:
			settled.Reset(quiet)
		}
	}
}

// untilViewEnds derives a context that ends with view. context.AfterFunc
// alone cancels on another goroutine when view has already ended, so work
// could start for a closed view; that case cancels before return instead.
func untilViewEnds(parent, view context.Context, cause error) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	stop := context.AfterFunc(view, func() { cancel(cause) })
	if view.Err() != nil {
		cancel(cause)
	}
	return ctx, func() {
		stop()
		cancel(context.Canceled)
	}
}
