package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type routingFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newRoutingFakeClock(start time.Time) *routingFakeClock {
	return &routingFakeClock{now: start}
}

func (c *routingFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *routingFakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return ctx.Err()
}

type attemptTestProvider struct {
	id           string
	singleFlight bool
	policy       providerretry.ProviderHTTPRetry
	send         func(ctx context.Context) (*http.Response, error)
}

func (p *attemptTestProvider) ID() string                    { return p.id }
func (p *attemptTestProvider) Models() []modelcall.ModelInfo { return []modelcall.ModelInfo{{ID: "m"}} }
func (p *attemptTestProvider) Profile() providerprofile.Profile {
	prof := providerprofile.Default()
	prof.UtilitySingleFlight = p.singleFlight
	return prof
}
func (p *attemptTestProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	ch, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	comp, _, err := modelcall.CollectStream(ch)
	return comp, err
}
func (p *attemptTestProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	resp, err := providerretry.RunProviderAttempts(ctx, providerretry.ProviderAttempt{
		ProviderID: p.id,
		Model:      req.Model,
		Policy:     p.policy,
		Send:       p.send,
	})
	if err != nil {
		return nil, err
	}
	_ = resp.Body.Close()
	return okStream(), nil
}

func TestRoutingCooldownConsumesSameCapacityWindowAndBlocksOverBudgetBeforeWrite(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)

	t.Run("cooldown consumes same capacity window as inner retries", func(t *testing.T) {
		clk := newRoutingFakeClock(t0)
		sched := providerretry.CapacityRetrySchedule{WindowMs: 10_000, InitialBackoffMs: 2000, MaxBackoffMs: 60000}
		gate := NewCapacityGate(CapacityPolicy{Retry: sched, CooldownMs: 6000})
		gate.now = clk.Now
		gate.wait = clk.Sleep
		// Seed a 6s cooldown on (route-a, m). Remaining window after cooldown is 4s.
		gate.NoteFailure("route-a", "m", &failure.ProviderOverloadedError{Status: 503})

		var sendOffsets []time.Duration
		p := &attemptTestProvider{
			id: "route-a",
			policy: providerretry.ProviderHTTPRetry{
				Statuses: []int{429},
				Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{503}, WaitHeaders: []string{"Retry-After"}},
			}.BindCapacitySchedule(sched).BindCapacityCoordinator(gate).BindClockAndSleep(clk.Now, clk.Sleep, func(time.Duration) time.Duration { return 0 }),
			send: func(ctx context.Context) (*http.Response, error) {
				httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
				sendOffsets = append(sendOffsets, clk.Now().Sub(t0))
				return &http.Response{StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
			},
		}
		client := testRoutingWithProvider(t, p, gate)
		_, err := client.Complete(t.Context(), modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		if _, ok := failure.AsProviderOverloaded(err); !ok {
			t.Fatalf("err = %v, want ProviderOverloadedError", err)
		}
		// Cooldown took 6s, first send at t=6s -> +2s retry at t=8s -> +4s would be t=12s >= 10s window -> stop!
		want := []time.Duration{6 * time.Second, 8 * time.Second}
		if len(sendOffsets) != len(want) || sendOffsets[0] != want[0] || sendOffsets[1] != want[1] {
			t.Fatalf("sendOffsets = %v, want %v", sendOffsets, want)
		}
	})

	t.Run("cooldown exceeding remaining budget returns immediately with zero writes", func(t *testing.T) {
		clk := newRoutingFakeClock(t0)
		sched := providerretry.CapacityRetrySchedule{WindowMs: 5000, InitialBackoffMs: 2000, MaxBackoffMs: 60000}
		gate := NewCapacityGate(CapacityPolicy{Retry: sched, CooldownMs: 10_000})
		gate.now = clk.Now
		gate.wait = clk.Sleep
		gate.NoteFailure("route-a", "m", &failure.ProviderOverloadedError{Status: 503})

		writes := 0
		p := &attemptTestProvider{
			id: "route-a",
			send: func(ctx context.Context) (*http.Response, error) {
				writes++
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
			},
		}
		client := testRoutingWithProvider(t, p, gate)
		_, err := client.Complete(t.Context(), modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		overloaded, ok := failure.AsProviderOverloaded(err)
		if !ok {
			t.Fatalf("err = %v, want ProviderOverloadedError", err)
		}
		if writes != 0 {
			t.Fatalf("writes = %d, want 0", writes)
		}
		if overloaded.RetryAfter != 10*time.Second {
			t.Fatalf("RetryAfter = %v, want 10s", overloaded.RetryAfter)
		}
		if clk.Now().Sub(t0) != 0 {
			t.Fatalf("clock advanced %v; must not sleep when cooldown consumes remaining budget", clk.Now().Sub(t0))
		}
	})
}

func TestRoutingRouteChangePreservesBudgetScopeAndWriteCount(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newRoutingFakeClock(t0)
	sched := providerretry.CapacityRetrySchedule{WindowMs: 10_000, InitialBackoffMs: 2000, MaxBackoffMs: 60000}
	gate := NewCapacityGate(CapacityPolicy{Retry: sched, CooldownMs: 30_000})
	gate.now = clk.Now
	gate.wait = clk.Sleep

	basePolicy := providerretry.ProviderHTTPRetry{
		Statuses: []int{429},
		Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{503}, WaitHeaders: []string{"Retry-After"}},
	}.BindCapacitySchedule(sched).BindCapacityCoordinator(gate).BindClockAndSleep(clk.Now, clk.Sleep, func(time.Duration) time.Duration { return 0 })

	routeA := &attemptTestProvider{
		id:     "route-a",
		policy: basePolicy,
		send: func(ctx context.Context) (*http.Response, error) {
			httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"15"}}, Body: http.NoBody}, nil
		},
	}
	var routeBWrites atomic.Int32
	routeB := &attemptTestProvider{
		id:     "route-b",
		policy: basePolicy,
		send: func(ctx context.Context) (*http.Response, error) {
			httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
			routeBWrites.Add(1)
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
		},
	}

	client := testRoutingWithProvider(t, routeA, gate)
	testutil.FailErr(t, "register routeB", client.registry.Register(routeB))

	// Anchor one logical call delivery budget across a route change from route-a -> route-b.
	logicalCtx := providerretry.WithDeliveryBudget(t.Context(),
		providerretry.WithBudgetClock(clk.Now),
		providerretry.WithCapacityWindow(10*time.Second),
	)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}}

	_, _, err := client.openWithCapacity(logicalCtx, &ModelSelection{ProviderID: "route-a", Model: "m"}, req)
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("route-a err = %v, want overloaded", err)
	}
	// route-a is now in cooldown, but route-b must NOT be cooled down.
	stream, _, err := client.openWithCapacity(logicalCtx, &ModelSelection{ProviderID: "route-b", Model: "m"}, req)
	testutil.FailErr(t, "route-b should succeed immediately without route-a cooldown", err)
	for range stream {
	}
	if routeBWrites.Load() != 1 {
		t.Fatalf("route-b writes = %d, want 1", routeBWrites.Load())
	}
	budget := providerretry.RequestDeliveryBudget(logicalCtx, clk.Now)
	if snap := budget.Snapshot(clk.Now()); snap.Writes != 2 {
		t.Fatalf("logical writes across route change = %d, want 2", snap.Writes)
	}
}

func TestCapacityGateWakeupCoordinationConcurrencyCases(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newRoutingFakeClock(t0)
	gate := NewCapacityGate(DefaultCapacityPolicy())
	gate.now = clk.Now
	gate.wakeupSpacing = 250 * time.Millisecond

	t.Run("canceling B preserves still-active A so C still staggers", func(t *testing.T) {
		gate.Reset()
		desired := t0.Add(2 * time.Second)
		deadline := t0.Add(5 * time.Minute)

		wakeA, ok := gate.ReserveWakeupWithin("p", "m", desired, deadline, true)
		if !ok || !wakeA.Equal(desired) {
			t.Fatalf("A wake=%v ok=%v, want %v true", wakeA, ok, desired)
		}
		wakeB, ok := gate.ReserveWakeupWithin("p", "m", desired, deadline, true)
		if !ok || !wakeB.Equal(desired.Add(250*time.Millisecond)) {
			t.Fatalf("B wake=%v ok=%v, want %v true", wakeB, ok, desired.Add(250*time.Millisecond))
		}
		// B cancels -> release B; A is still live!
		gate.ReleaseWakeup("p", "m", wakeB)

		wakeC, ok := gate.ReserveWakeupWithin("p", "m", desired, deadline, true)
		if !ok || !wakeC.Equal(desired.Add(250*time.Millisecond)) {
			t.Fatalf("C wake=%v ok=%v, want %v (must stagger past still-active A)", wakeC, ok, desired.Add(250*time.Millisecond))
		}
	})

	t.Run("short-budget caller whose reservation does not fit cannot push longer caller", func(t *testing.T) {
		gate.Reset()
		desired := t0.Add(2 * time.Second)
		shortDeadline := t0.Add(2 * time.Second) // desired == deadline -> impossible
		longDeadline := t0.Add(5 * time.Minute)

		if _, ok := gate.ReserveWakeupWithin("p", "m", desired, shortDeadline, true); ok {
			t.Fatal("impossible short-budget reservation must be rejected")
		}
		wakeLong, ok := gate.ReserveWakeupWithin("p", "m", desired, longDeadline, true)
		if !ok || !wakeLong.Equal(desired) {
			t.Fatalf("long-budget caller got wake=%v ok=%v, want unpushed %v true", wakeLong, ok, desired)
		}
	})

	t.Run("distant private backoff does not act as shared cooldown for earlier eligible peer", func(t *testing.T) {
		gate.Reset()
		deadline := t0.Add(5 * time.Minute)
		distant := t0.Add(60 * time.Second)
		early := t0.Add(2 * time.Second)

		wakeA, ok := gate.ReserveWakeupWithin("p", "m", distant, deadline, true)
		if !ok || !wakeA.Equal(distant) {
			t.Fatalf("A wake=%v ok=%v", wakeA, ok)
		}
		wakeB, ok := gate.ReserveWakeupWithin("p", "m", early, deadline, true)
		if !ok || !wakeB.Equal(early) {
			t.Fatalf("earlier peer B wake=%v ok=%v, want unblocked %v true", wakeB, ok, early)
		}
	})
}

func TestRoutingCancellationDuringBackoffDoesNotCancelPeer(t *testing.T) {
	plane := NewUtilityPlane()
	backoffEntered := make(chan struct{})
	peerRunning := make(chan struct{})
	releasePeer := make(chan struct{})

	policy := providerretry.ProviderHTTPRetry{
		Statuses: []int{429},
		Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{503}, WaitHeaders: []string{"Retry-After"}},
	}.BindCapacitySchedule(providerretry.CapacityRetrySchedule{
		WindowMs: 5000, InitialBackoffMs: 1000, MaxBackoffMs: 5000,
	}).BindClockAndSleep(nil, func(ctx context.Context, _ time.Duration) error {
		close(backoffEntered)
		<-ctx.Done()
		return ctx.Err()
	}, func(time.Duration) time.Duration { return 0 })

	var writes atomic.Int32
	p := &attemptTestProvider{
		id:           "local-single",
		singleFlight: true,
		policy:       policy,
		send: func(ctx context.Context) (*http.Response, error) {
			writes.Add(1)
			return &http.Response{StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
		},
	}
	client := testRoutingWithProvider(t, p, NewCapacityGate(testCapacityPolicy()))
	client.plane = plane
	client.registry.SetUtilityPlane(plane)

	callCtx, cancelCall := context.WithCancel(t.Context())
	callDone := make(chan error, 1)
	go func() {
		_, err := client.Complete(callCtx, modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		callDone <- err
	}()

	<-backoffEntered
	// Peer acquires the single-flight lane while foreground is in capacity backoff.
	peerDone := make(chan error, 1)
	go func() {
		_, rel, err := plane.acquireLane(t.Context(), p, UtilityClassOverlay)
		if err != nil {
			peerDone <- err
			return
		}
		close(peerRunning)
		<-releasePeer
		rel()
		peerDone <- nil
	}()

	<-peerRunning
	// Cancel the waiting foreground caller; peer must continue unaffected.
	cancelCall()
	if err := <-callDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled caller err = %v, want context.Canceled", err)
	}
	if writes.Load() != 1 {
		t.Fatalf("writes = %d, want 1", writes.Load())
	}
	close(releasePeer)
	testutil.FailErr(t, "peer must finish unaffected by canceled waiter", <-peerDone)
}
