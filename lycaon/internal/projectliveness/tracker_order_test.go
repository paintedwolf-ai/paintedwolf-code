package projectliveness

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type ctxKey string

type orderedTestHandler struct {
	mu              sync.Mutex
	watchRunning    map[string]bool
	events          []string
	lastCtxValues   map[string]any
	lastParkCtx     context.Context
	parkErr         error
	activateErr     error
	delayProject    string
	parkEntered     chan string
	parkRelease     chan struct{}
	parkReleaseOnce sync.Once
	activateDone    chan string
	parkDone        chan string
	delayOnce       sync.Once
}

func newOrderedTestHandler() *orderedTestHandler {
	return &orderedTestHandler{
		watchRunning:  map[string]bool{},
		lastCtxValues: map[string]any{},
		activateDone:  make(chan string, 16),
		parkDone:      make(chan string, 16),
	}
}

func (h *orderedTestHandler) releasePark() {
	if h.parkRelease != nil {
		h.parkReleaseOnce.Do(func() { close(h.parkRelease) })
	}
}

func (h *orderedTestHandler) OnProjectActivate(ctx context.Context, projectID string) error {
	h.mu.Lock()
	h.watchRunning[projectID] = true
	h.events = append(h.events, "activate:"+projectID)
	h.lastCtxValues["activate:"+projectID] = ctx.Value(ctxKey("trace"))
	err := h.activateErr
	h.mu.Unlock()
	h.activateDone <- projectID
	return err
}

func (h *orderedTestHandler) OnProjectPark(ctx context.Context, projectID string) error {
	h.mu.Lock()
	h.lastParkCtx = ctx
	h.mu.Unlock()
	if projectID == h.delayProject && h.parkEntered != nil {
		h.delayOnce.Do(func() {
			h.parkEntered <- projectID
			<-h.parkRelease
		})
	}
	h.mu.Lock()
	h.watchRunning[projectID] = false
	h.events = append(h.events, "park:"+projectID)
	h.lastCtxValues["park:"+projectID] = ctx.Value(ctxKey("trace"))
	err := h.parkErr
	h.mu.Unlock()
	h.parkDone <- projectID
	return err
}

func waitSignal(t *testing.T, ch <-chan string, want string) {
	t.Helper()
	got := <-ch
	if got != want {
		t.Fatalf("got signal %q, want %q", got, want)
	}
}

func TestUncontendedParkNowPreservesCallerContextAndSynchronousDelivery(t *testing.T) {
	h := newOrderedTestHandler()
	h.parkErr = errors.New("external stop failed")
	tr := New(Config{ParkGrace: time.Hour, Handler: h})
	defer tr.Close()

	rel := tr.ClaimWorkspace("p1")
	rel()

	ctx := context.WithValue(context.Background(), ctxKey("trace"), "caller-123")
	if !tr.ParkNow(ctx, "p1") {
		t.Fatal("expected ParkNow to park p1")
	}

	// Synchronous delivery completed before ParkNow returned, with caller context and no retry loop on error.
	h.mu.Lock()
	defer h.mu.Unlock()
	if got := h.lastCtxValues["park:p1"]; got != "caller-123" {
		t.Fatalf("ParkNow context value = %v, want caller-123", got)
	}
	if !slices.Equal(h.events, []string{"park:p1"}) {
		t.Fatalf("events = %v, want single [park:p1] with no retry on error", h.events)
	}
}

func TestDelayedGraceParkConvergesAfterReclaimAndDoesNotBlockOtherProjects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newOrderedTestHandler()
		h.delayProject = "p1"
		h.parkEntered = make(chan string, 1)
		h.parkRelease = make(chan struct{})
		tr := New(Config{ParkGrace: 10 * time.Millisecond, Handler: h})
		defer tr.Close()
		defer h.releasePark()

		rel1 := tr.ClaimWorkspace("p1")
		rel1()

		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		waitSignal(t, h.parkEntered, "p1")

		// Independent project p2 progresses synchronously while p1's handler is blocked.
		rel2 := tr.ClaimWorkspace("p2")
		rel2()
		if !tr.ParkNow(context.Background(), "p2") {
			t.Fatal("expected independent p2 ParkNow to succeed while p1 is blocked")
		}
		waitSignal(t, h.parkDone, "p2")

		// Reclaim p1 while p1's OnProjectPark is still blocked.
		rel1Again := tr.ClaimWorkspace("p1")
		defer rel1Again()

		// Release p1's delayed park; serialized delivery must follow with activate:p1.
		h.releasePark()
		waitSignal(t, h.parkDone, "p1")
		waitSignal(t, h.activateDone, "p1")
		synctest.Wait()

		h.mu.Lock()
		defer h.mu.Unlock()
		if tr.IsParked("p1") || !h.watchRunning["p1"] {
			t.Fatalf("final p1 state = (parked=%t, watchRunning=%t), want (false, true); events=%v",
				tr.IsParked("p1"), h.watchRunning["p1"], h.events)
		}
		wantEvents := []string{"park:p2", "park:p1", "activate:p1"}
		if !slices.Equal(h.events, wantEvents) {
			t.Fatalf("events = %v, want %v", h.events, wantEvents)
		}
	})
}

func TestDelayedEvictionParkConvergesAndSmallCapProtectsWorkspaceAndTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newOrderedTestHandler()
		h.delayProject = "p-oldest"
		h.parkEntered = make(chan string, 1)
		h.parkRelease = make(chan struct{})
		now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			now = now.Add(time.Second)
			return now
		}
		tr := New(Config{
			ParkGrace:         time.Hour,
			MaxActiveProjects: 4,
			Handler:           h,
			Now:               clock,
		})
		defer tr.Close()
		defer h.releasePark()

		// Protected by active workspace claim and active turn.
		relWorkspace := tr.ClaimWorkspace("p-workspace")
		defer relWorkspace()
		relTurn := tr.ClaimTurn("p-turn", "turn-1")
		defer relTurn()

		// Two eligible idle candidates: p-oldest became idle before p-newer-idle.
		relOldest := tr.ClaimWorkspace("p-oldest")
		relOldest()
		relNewerIdle := tr.ClaimWorkspace("p-newer-idle")
		relNewerIdle()

		// Claiming p-new exceeds cap (5 > 4) and must evict p-oldest, preserving
		// p-newer-idle, p-workspace, and p-turn.
		relNew := tr.ClaimWorkspace("p-new")
		defer relNew()

		if tr.IsParked("p-workspace") || tr.IsParked("p-turn") || tr.IsParked("p-newer-idle") {
			t.Fatalf("only oldest idle project may be evicted: workspace=%t turn=%t newerIdle=%t",
				tr.IsParked("p-workspace"), tr.IsParked("p-turn"), tr.IsParked("p-newer-idle"))
		}
		if !tr.IsParked("p-oldest") {
			t.Fatal("expected p-oldest to be selected for eviction")
		}
		waitSignal(t, h.parkEntered, "p-oldest")

		// Reclaiming p-oldest while its park is held pushes active count over cap again,
		// evicting the remaining idle candidate (p-newer-idle) while keeping p-workspace
		// and p-turn protected.
		relReclaim := tr.ClaimWorkspace("p-oldest")
		waitSignal(t, h.parkDone, "p-newer-idle")
		if tr.IsParked("p-workspace") || tr.IsParked("p-turn") || !tr.IsParked("p-newer-idle") {
			t.Fatalf("expected p-newer-idle evicted while protected projects stay active: workspace=%t turn=%t newerIdle=%t",
				tr.IsParked("p-workspace"), tr.IsParked("p-turn"), tr.IsParked("p-newer-idle"))
		}
		relReclaim()
		tr.ParkNow(context.Background(), "p-oldest")
		relFinal := tr.ClaimWorkspace("p-oldest")
		defer relFinal()

		h.releasePark()
		waitSignal(t, h.parkDone, "p-oldest")
		waitSignal(t, h.activateDone, "p-oldest")
		synctest.Wait()

		h.mu.Lock()
		defer h.mu.Unlock()
		if tr.IsParked("p-oldest") || !h.watchRunning["p-oldest"] {
			t.Fatalf("p-oldest final state = (parked=%t, watchRunning=%t), want (false, true); events=%v",
				tr.IsParked("p-oldest"), h.watchRunning["p-oldest"], h.events)
		}
		wantEvents := []string{"park:p-newer-idle", "park:p-oldest", "activate:p-oldest"}
		if !slices.Equal(h.events, wantEvents) {
			t.Fatalf("events = %v, want %v", h.events, wantEvents)
		}
	})
}

func TestCloseDuringHeldHandlerStopsPostCloseTransitions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newOrderedTestHandler()
		h.delayProject = "p1"
		h.parkEntered = make(chan string, 1)
		h.parkRelease = make(chan struct{})
		tr := New(Config{ParkGrace: 10 * time.Millisecond, Handler: h})
		defer tr.Close()
		defer h.releasePark()
		rel := tr.ClaimWorkspace("p1")
		rel()

		time.Sleep(10 * time.Millisecond)
		synctest.Wait()
		waitSignal(t, h.parkEntered, "p1")

		// Queue a reclaim before Close, then Close while park is still held.
		rel2 := tr.ClaimWorkspace("p1")
		defer rel2()
		tr.Close()

		// Tracker cancellation must cancel the handler's tracker-derived context independently of caller context.
		h.mu.Lock()
		parkCtx := h.lastParkCtx
		h.mu.Unlock()
		if parkCtx == nil || !errors.Is(parkCtx.Err(), context.Canceled) {
			t.Fatalf("expected held grace-park context to be canceled by Close, got %v", parkCtx)
		}

		h.releasePark()
		waitSignal(t, h.parkDone, "p1")
		synctest.Wait()

		h.mu.Lock()
		defer h.mu.Unlock()
		if !slices.Equal(h.events, []string{"park:p1"}) {
			t.Fatalf("expected no post-close transitions after park:p1, got %v", h.events)
		}
	})
}

func TestParkNowAfterCloseReturnsFalseWithoutMutation(t *testing.T) {
	h := newOrderedTestHandler()
	tr := New(Config{ParkGrace: time.Hour, Handler: h})

	rel := tr.ClaimWorkspace("p1")
	rel()
	tr.Close()

	if tr.ParkNow(context.Background(), "p1") {
		t.Fatal("expected ParkNow after Close to return false")
	}
	if tr.IsParked("p1") {
		t.Fatal("expected ParkNow after Close not to mutate parked state")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.events) != 0 {
		t.Fatalf("expected no lifecycle callbacks after Close, got %v", h.events)
	}
}

func TestEvictionProtectsActiveSessionClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newOrderedTestHandler()
		now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
		clock := func() time.Time {
			now = now.Add(time.Second)
			return now
		}
		tr := New(Config{
			ParkGrace:         time.Hour,
			MaxActiveProjects: 2,
			Sessions: stubErrActivityChecker{
				active: map[string]bool{"p-session": true, "p-idle": false},
			},
			Handler: h,
			Now:     clock,
		})
		defer tr.Close()

		// p-session is oldest and has an active session reported by HasActiveProjectSessions.
		tr.ClaimWorkspace("p-session")()

		// p-idle is newer and has no active claims or sessions.
		relIdle := tr.ClaimWorkspace("p-idle")
		relIdle()

		// Claiming p-new exceeds MaxActiveProjects (3 > 2); eviction must
		// spare p-session and evict p-idle instead.
		relNew := tr.ClaimWorkspace("p-new")
		defer relNew()
		synctest.Wait()

		if tr.IsParked("p-session") {
			t.Fatal("expected eviction to respect active session on p-session")
		}
		if !tr.IsParked("p-idle") {
			t.Fatal("expected idle project p-idle to be evicted instead of p-session")
		}
	})
}

type stubErrActivityChecker struct {
	active map[string]bool
	errs   map[string]error
}

func (c stubErrActivityChecker) HasActiveProjectSessions(_ context.Context, projectID string, _ time.Time) (bool, error) {
	if err := c.errs[projectID]; err != nil {
		return false, err
	}
	return c.active[projectID], nil
}

func TestEvictionRespectsHasActiveProjectSessionsAndFailsClosedOnError(t *testing.T) {
	t.Run("active_chat_from_checker_spared_at_limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newOrderedTestHandler()
			now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time {
				now = now.Add(time.Second)
				return now
			}
			tr := New(Config{
				ParkGrace:         time.Hour,
				MaxActiveProjects: 2,
				Sessions: stubErrActivityChecker{
					active: map[string]bool{"p-chat": true, "p-idle": false},
				},
				Handler: h,
				Now:     clock,
			})
			defer tr.Close()

			// p-chat is oldest, workspace closed, but has an active chat via HasActiveProjectSessions.
			tr.ClaimWorkspace("p-chat")()
			// p-idle is newer and has no active chat.
			tr.ClaimWorkspace("p-idle")()

			relNew := tr.ClaimWorkspace("p-new")
			defer relNew()
			synctest.Wait()

			if tr.IsParked("p-chat") {
				t.Fatal("expected eviction to spare p-chat with active sessions from HasActiveProjectSessions")
			}
			if !tr.IsParked("p-idle") {
				t.Fatal("expected idle project p-idle to be evicted instead of p-chat")
			}
		})
	})

	t.Run("checker_error_fails_closed_at_limit", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			h := newOrderedTestHandler()
			now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
			clock := func() time.Time {
				now = now.Add(time.Second)
				return now
			}
			tr := New(Config{
				ParkGrace:         time.Hour,
				MaxActiveProjects: 2,
				Sessions: stubErrActivityChecker{
					errs: map[string]error{"p-err": errors.New("db busy")},
				},
				Handler: h,
				Now:     clock,
			})
			defer tr.Close()

			tr.ClaimWorkspace("p-err")()
			tr.ClaimWorkspace("p-idle")()

			relNew := tr.ClaimWorkspace("p-new")
			defer relNew()
			synctest.Wait()

			if tr.IsParked("p-err") {
				t.Fatal("expected eviction to fail closed and NOT park p-err when HasActiveProjectSessions errors")
			}
			if !tr.IsParked("p-idle") {
				t.Fatal("expected idle project p-idle to be evicted instead of p-err")
			}
		})
	})
}
