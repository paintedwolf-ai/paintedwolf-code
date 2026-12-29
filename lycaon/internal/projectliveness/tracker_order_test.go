package projectliveness

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

type ctxKey string

type orderedTestHandler struct {
	mu            sync.Mutex
	watchRunning  map[string]bool
	events        []string
	lastCtxValues map[string]any
	parkErr       error
	activateErr   error
	delayProject  string
	parkEntered   chan string
	parkRelease   chan struct{}
	activateDone  chan string
	parkDone      chan string
	delayOnce     sync.Once
}

func newOrderedTestHandler() *orderedTestHandler {
	return &orderedTestHandler{
		watchRunning:  map[string]bool{},
		lastCtxValues: map[string]any{},
		activateDone:  make(chan string, 16),
		parkDone:      make(chan string, 16),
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
	select {
	case got := <-ch:
		if got != want {
			t.Fatalf("got signal %q, want %q", got, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %q", want)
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
	h := newOrderedTestHandler()
	h.delayProject = "p1"
	h.parkEntered = make(chan string, 1)
	h.parkRelease = make(chan struct{})

	tr := New(Config{ParkGrace: 10 * time.Millisecond, Handler: h})
	defer tr.Close()

	rel1 := tr.ClaimWorkspace("p1")
	rel1()

	// Wait until grace park enters OnProjectPark for p1.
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
	close(h.parkRelease)
	waitSignal(t, h.parkDone, "p1")
	waitSignal(t, h.activateDone, "p1")

	h.mu.Lock()
	defer h.mu.Unlock()
	if tr.IsParked("p1") || !h.watchRunning["p1"] {
		t.Fatalf("final p1 state = (parked=%t, watchRunning=%t), want (false, true); events=%v",
			tr.IsParked("p1"), h.watchRunning["p1"], h.events)
	}
}

func TestDelayedEvictionParkConvergesAndSmallCapProtectsWorkspaceAndTurn(t *testing.T) {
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
		MaxActiveProjects: 2,
		Handler:           h,
		Now:               clock,
	})
	defer tr.Close()

	// Protected by active workspace claim and active turn.
	relWorkspace := tr.ClaimWorkspace("p-workspace")
	defer relWorkspace()
	relTurn := tr.ClaimTurn("p-turn", "turn-1")
	defer relTurn()

	// Oldest eligible idle project.
	relOldest := tr.ClaimWorkspace("p-oldest")
	relOldest()

	// Claiming p-new triggers cap eviction of p-oldest (never p-workspace or p-turn).
	relNew := tr.ClaimWorkspace("p-new")
	defer relNew()

	if tr.IsParked("p-workspace") || tr.IsParked("p-turn") {
		t.Fatalf("protected projects must not be evicted: workspace=%t turn=%t",
			tr.IsParked("p-workspace"), tr.IsParked("p-turn"))
	}
	waitSignal(t, h.parkEntered, "p-oldest")

	// Rapid reclaim then explicit ParkNow then reclaim again while park is held.
	relReclaim := tr.ClaimWorkspace("p-oldest")
	relReclaim()
	tr.ParkNow(context.Background(), "p-oldest")
	relFinal := tr.ClaimWorkspace("p-oldest")
	defer relFinal()

	close(h.parkRelease)
	waitSignal(t, h.parkDone, "p-oldest")
	waitSignal(t, h.activateDone, "p-oldest")

	h.mu.Lock()
	defer h.mu.Unlock()
	if tr.IsParked("p-oldest") || !h.watchRunning["p-oldest"] {
		t.Fatalf("p-oldest final state = (parked=%t, watchRunning=%t), want (false, true); events=%v",
			tr.IsParked("p-oldest"), h.watchRunning["p-oldest"], h.events)
	}
}

func TestCloseDuringHeldHandlerStopsPostCloseTransitions(t *testing.T) {
	h := newOrderedTestHandler()
	h.delayProject = "p1"
	h.parkEntered = make(chan string, 1)
	h.parkRelease = make(chan struct{})

	tr := New(Config{ParkGrace: 10 * time.Millisecond, Handler: h})
	rel := tr.ClaimWorkspace("p1")
	rel()

	waitSignal(t, h.parkEntered, "p1")
	// Queue a reclaim before Close, then Close while park is still held.
	rel2 := tr.ClaimWorkspace("p1")
	defer rel2()
	tr.Close()

	close(h.parkRelease)
	waitSignal(t, h.parkDone, "p1")

	select {
	case got := <-h.activateDone:
		t.Fatalf("unexpected post-close activate for %q", got)
	case <-time.After(30 * time.Millisecond):
	}
}
