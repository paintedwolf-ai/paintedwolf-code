package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptrace"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type scriptedStreamProvider struct {
	id    string
	calls int
	fn    func(n int) (<-chan modelcall.StreamChunk, error)
}

func (p *scriptedStreamProvider) ID() string { return p.id }
func (p *scriptedStreamProvider) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: "m"}}
}
func (p *scriptedStreamProvider) Profile() providerprofile.Profile {
	return providerprofile.Default()
}
func (p *scriptedStreamProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	ch, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	completion, _, err := modelcall.CollectStream(ch)
	return completion, err
}
func (p *scriptedStreamProvider) Stream(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	p.calls++
	return p.fn(p.calls)
}

func okStream() <-chan modelcall.StreamChunk {
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: "ok", Done: true}
	close(ch)
	return ch
}

func testRoutingWithProvider(t *testing.T, p modelcall.Provider, gate *CapacityGate) *RoutingClient {
	t.Helper()
	t.Setenv("LYCAON_LLM_MOCK", "")
	tmp := t.TempDir()
	catalog, err := NewProviderCatalogAt(filepath.Join(tmp, "providers.local.yaml"))
	testutil.FailErr(t, "NewProviderCatalogAt", err)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry", err)
	if err := registry.Register(p); err != nil {
		t.Fatalf("Register: %v", err)
	}
	return NewRoutingClient(registry, nil, nil, nil, gate, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: p.ID(), Model: "m"}, nil
	})
}

func TestRoutingClientDoesNotReopenExhaustedOverload(t *testing.T) {
	scripted := &scriptedStreamProvider{
		id: "scripted",
		fn: func(int) (<-chan modelcall.StreamChunk, error) {
			return nil, &failure.ProviderOverloadedError{ProviderID: "scripted", Status: 503, Detail: "busy"}
		},
	}
	client := testRoutingWithProvider(t, scripted, NewCapacityGate(testCapacityPolicy()))
	_, err := client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
	})
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("err = %v want overloaded", err)
	}
	if scripted.calls != 1 {
		t.Fatalf("calls = %d want 1 (routing must never reopen an exhausted capacity attempt)", scripted.calls)
	}
}

func TestRoutingClientDoesNotHoldRateLimit(t *testing.T) {
	scripted := &scriptedStreamProvider{
		id: "scripted",
		fn: func(int) (<-chan modelcall.StreamChunk, error) {
			return nil, &failure.ProviderRateLimitedError{ProviderID: "scripted", Status: 429, Detail: "quota"}
		},
	}
	client := testRoutingWithProvider(t, scripted, NewCapacityGate(testCapacityPolicy()))
	_, err := client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
	})
	if _, ok := failure.AsProviderRateLimited(err); !ok {
		t.Fatalf("err = %v want rate limited", err)
	}
	if scripted.calls != 1 {
		t.Fatalf("calls = %d want 1", scripted.calls)
	}
}

func TestRoutingClientWithoutGateDoesNotHold(t *testing.T) {
	scripted := &scriptedStreamProvider{
		id: "scripted",
		fn: func(int) (<-chan modelcall.StreamChunk, error) {
			return nil, &failure.ProviderOverloadedError{ProviderID: "scripted", Status: 503, Detail: "busy"}
		},
	}
	client := testRoutingWithProvider(t, scripted, nil)
	_, err := client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}},
	})
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("err = %v want overloaded", err)
	}
	if scripted.calls != 1 {
		t.Fatalf("calls = %d want 1", scripted.calls)
	}
}

type admissionProvider struct {
	scriptedStreamProvider
	local bool
}

func (p *admissionProvider) Profile() providerprofile.Profile {
	profile := providerprofile.Default()
	profile.UtilitySingleFlight = p.local
	return profile
}

func TestRoutingAdmissionCoversOpeningAndStream(t *testing.T) {
	opening := make(chan struct{})
	opened := make(chan struct{})
	upstream := make(chan modelcall.StreamChunk)
	p := &admissionProvider{local: true, scriptedStreamProvider: scriptedStreamProvider{id: "local", fn: func(int) (<-chan modelcall.StreamChunk, error) {
		close(opening)
		<-opened
		return upstream, nil
	}}}
	client := testRoutingWithProvider(t, p, nil)
	client.plane = NewUtilityPlane()
	client.plane.lanes.overlayWait = time.Millisecond
	result := make(chan (<-chan modelcall.StreamChunk), 1)
	go func() {
		ch, err := client.Stream(t.Context(), modelcall.CompletionRequest{})
		if err != nil {
			t.Error(err)
			return
		}
		result <- ch
	}()
	decorated, err := client.registry.Get("local")
	testutil.FailErr(t, "get decorated local provider", err)
	<-opening
	assertOverlayBusy(t, client.plane, decorated)
	close(opened)
	ch := <-result
	assertOverlayBusy(t, client.plane, decorated)
	close(upstream)
	for range ch {
	}
	_, done, err := client.plane.acquireLane(t.Context(), p, UtilityClassRequested)
	testutil.FailErr(t, "utility after stream", err)
	done()
}

func assertOverlayBusy(t *testing.T, plane *UtilityPlane, p modelcall.Provider) {
	t.Helper()
	summarizer := &RegistrySummarizer{Plane: plane, Class: UtilityClassOverlay, Purpose: "warm_seed"}
	_, err := summarizer.completeUtility(t.Context(), p, "m", modelcall.CompletionRequest{})
	if !errors.Is(err, ErrLiteBusy) {
		t.Fatalf("overlay admission = %v want busy", err)
	}
	if plane.Snapshot().State != SlotReady {
		t.Fatal("admission contention marked lite unavailable")
	}
}

func TestRoutingAdmissionReleasesOpeningFailure(t *testing.T) {
	failed := errors.New("opening failed")
	p := &admissionProvider{local: true, scriptedStreamProvider: scriptedStreamProvider{id: "local", fn: func(int) (<-chan modelcall.StreamChunk, error) { return nil, failed }}}
	client := testRoutingWithProvider(t, p, nil)
	client.plane = NewUtilityPlane()
	_, err := client.Stream(t.Context(), modelcall.CompletionRequest{})
	if !errors.Is(err, failed) {
		t.Fatalf("stream = %v", err)
	}
	_, done, err := client.plane.acquireLane(t.Context(), p, UtilityClassRequested)
	testutil.FailErr(t, "utility after open failure", err)
	done()
}

func TestRoutingAdmissionPreservesHostedConcurrency(t *testing.T) {
	opening := make(chan struct{})
	opened := make(chan struct{})
	p := &admissionProvider{scriptedStreamProvider: scriptedStreamProvider{id: "hosted", fn: func(int) (<-chan modelcall.StreamChunk, error) {
		close(opening)
		<-opened
		return okStream(), nil
	}}}
	client := testRoutingWithProvider(t, p, nil)
	client.plane = NewUtilityPlane()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, err := client.Complete(t.Context(), modelcall.CompletionRequest{})
		if err != nil {
			t.Error(err)
		}
	}()
	<-opening
	_, done, err := client.plane.acquireLane(t.Context(), p, UtilityClassOverlay)
	testutil.FailErr(t, "hosted utility during foreground", err)
	done()
	close(opened)
	<-finished
}

func TestStreamAdmissionDrainsBeforeRelease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	upstream := make(chan modelcall.StreamChunk)
	released := make(chan struct{})
	out := releaseAfterStream(ctx, upstream, func() { close(released) })
	cancel()
	upstream <- modelcall.StreamChunk{Content: "abandoned"}
	select {
	case <-released:
		t.Fatal("admission released before upstream closed")
	default:
	}
	close(upstream)
	for range out {
	}
	<-released
}

func TestStreamAdmissionHandlesAbsentStream(t *testing.T) {
	released := false
	if out := releaseAfterStream(t.Context(), nil, func() { released = true }); out != nil || !released {
		t.Fatal("absent stream retained admission")
	}
	upstream := okStream()
	if out := releaseAfterStream(t.Context(), upstream, nil); out != upstream {
		t.Fatal("unrestricted stream was wrapped")
	}
}

type blockingUtilityProvider struct {
	admissionProvider
	entered chan struct{}
}

func (p *blockingUtilityProvider) Complete(ctx context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	close(p.entered)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestRoutingForegroundPreemptsActiveBackgroundUtility(t *testing.T) {
	for purpose, class := range map[string]UtilityClass{"warm_seed": UtilityClassOverlay, "compaction": UtilityClassBackground, "session_title": UtilityClassGift} {
		t.Run(purpose, func(t *testing.T) {
			p := &blockingUtilityProvider{
				admissionProvider: admissionProvider{local: true, scriptedStreamProvider: scriptedStreamProvider{
					id: "local",
					fn: func(int) (<-chan modelcall.StreamChunk, error) { return okStream(), nil },
				}},
				entered: make(chan struct{}),
			}
			client := testRoutingWithProvider(t, p, nil)
			client.plane = NewUtilityPlane()
			decorated, err := client.registry.Get("local")
			testutil.FailErr(t, "get decorated local provider", err)
			sum := &RegistrySummarizer{Plane: client.plane, Purpose: purpose, Class: class}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := sum.completeUtility(ctx, decorated, "m", modelcall.CompletionRequest{})
				done <- err
			}()
			<-p.entered
			foreground, stop := context.WithTimeout(t.Context(), 2*time.Second)
			defer stop()
			stream, err := client.Stream(foreground, modelcall.CompletionRequest{})
			testutil.FailErr(t, "admit foreground over active background work", err)
			for range stream {
			}
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("background result = %v", err)
			}
			if state := client.plane.Snapshot().State; state != SlotReady {
				t.Fatalf("preemption changed slot health to %v", state)
			}
		})
	}
}

type transportProvider struct {
	scriptedStreamProvider
	send func(context.Context) (*http.Response, error)
}

func (p *transportProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	p.calls++
	resp, err := providerretry.RunProviderAttempts(ctx, providerretry.ProviderAttempt{
		ProviderID: p.ID(), Model: req.Model, Send: p.send,
		Policy: providerretry.ProviderHTTPRetry{Transport: &providerretry.ProviderTransportRetry{MaxRetries: 1, MaxWaitMs: 1, BackoffMs: []int{1}}},
	})
	if err != nil {
		return nil, err
	}
	resp.Body.Close()
	return okStream(), nil
}

func TestRoutingSharesDeliveredRetryBudget(t *testing.T) {
	p := &transportProvider{scriptedStreamProvider: scriptedStreamProvider{id: "test"}}
	client := testRoutingWithProvider(t, p, NewCapacityGate(testCapacityPolicy()))
	synctest.Test(t, func(t *testing.T) {
		writes := 0
		p.send = func(ctx context.Context) (*http.Response, error) {
			writes++
			httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
			time.Sleep(time.Second)
			return nil, context.DeadlineExceeded
		}
		var events []providerretry.RetryAttempt
		ctx := providerretry.WithRetryObserver(t.Context(), func(a providerretry.RetryAttempt) { events = append(events, a) })
		req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}}
		_, _, err := client.openWithCapacity(ctx, &ModelSelection{ProviderID: p.ID(), Model: "m"}, req)
		if writes != 1 || p.calls != 1 || len(events) != 0 {
			t.Fatalf("writes=%d dispatches=%d events=%+v; written silence must terminate with zero replay", writes, p.calls, events)
		}
		e, ok := failure.AsProviderSilent(err)
		if !ok || e.Attempts != 1 || e.Writes != 1 || !e.Uncertain() || e.Elapsed != time.Second {
			t.Fatalf("silent error = %+v", e)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		_, _, err = client.openWithCapacity(canceled, &ModelSelection{ProviderID: p.ID(), Model: "m"}, req)
		if !errors.Is(err, context.Canceled) || writes != 1 {
			t.Fatalf("cooldown cancellation: err=%v writes=%d", err, writes)
		}
	})
}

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
			// First rejection at t=0s retries at t=2s (+2s), then second rejection asks for 15s -> exhausts at t=2s.
			if clk.Now().Sub(t0) == 0 {
				return &http.Response{StatusCode: 503, Header: http.Header{}, Body: http.NoBody}, nil
			}
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"15"}}, Body: http.NoBody}, nil
		},
	}
	var routeBWrites atomic.Int32
	routeB := &attemptTestProvider{
		id:     "route-b",
		policy: basePolicy,
		send: func(ctx context.Context) (*http.Response, error) {
			httptrace.ContextClientTrace(ctx).WroteRequest(httptrace.WroteRequestInfo{})
			n := routeBWrites.Add(1)
			if n == 1 {
				// At t=2s (remaining 8s), a 4s Retry-After fits -> sends again at t=6s.
				return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"4"}}, Body: http.NoBody}, nil
			}
			// At t=6s (remaining 4s), a 5s Retry-After exceeds the original 10s budget -> refused without another send!
			return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"5"}}, Body: http.NoBody}, nil
		},
	}

	var currentRoute string
	client := testRoutingWithProvider(t, routeA, gate)
	testutil.FailErr(t, "register routeB", client.registry.Register(routeB))
	client.resolve = func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: currentRoute, Model: "m"}, nil
	}

	// Production entry point (RoutingClient.Stream) with a shared logical-call budget
	// across an explicit caller route change from route-a -> route-b.
	logicalCtx := providerretry.WithDeliveryBudget(t.Context(),
		providerretry.WithBudgetClock(clk.Now),
		providerretry.WithCapacityWindow(10*time.Second),
	)
	req := modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}}

	currentRoute = "route-a"
	_, err := client.Stream(logicalCtx, req)
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("route-a err = %v, want overloaded", err)
	}
	if got := clk.Now().Sub(t0); got != 2*time.Second {
		t.Fatalf("elapsed after route-a = %v, want 2s", got)
	}
	// route-a is now in cooldown, but route-b must NOT inherit route-a's cooldown.
	currentRoute = "route-b"
	_, err = client.Stream(logicalCtx, req)
	if _, ok := failure.AsProviderOverloaded(err); !ok {
		t.Fatalf("route-b err = %v, want overloaded when late retry exceeds original 10s window", err)
	}
	if routeBWrites.Load() != 2 {
		t.Fatalf("route-b writes = %d, want 2 (late retry past original 10s window must be refused)", routeBWrites.Load())
	}
	if got := clk.Now().Sub(t0); got != 6*time.Second {
		t.Fatalf("elapsed after route-b = %v, want 6s", got)
	}
	budget := providerretry.RequestDeliveryBudget(logicalCtx, clk.Now)
	if snap := budget.Snapshot(clk.Now()); snap.Writes != 4 || snap.Elapsed != 6*time.Second {
		t.Fatalf("logical snapshot across route change = %+v, want Writes=4 Elapsed=6s", snap)
	}
}

func TestCapacityGateWakeupCoordinationConcurrencyCases(t *testing.T) {
	t0 := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	clk := newRoutingFakeClock(t0)
	gate := NewCapacityGate(CapacityPolicy{
		Retry:      providerretry.CapacityRetrySchedule{WindowMs: 300_000, InitialBackoffMs: 2000, MaxBackoffMs: 60_000},
		CooldownMs: 30_000,
	})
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

	t.Run("peer NoteSuccess clears cooldown while preserving live wakeup spacing", func(t *testing.T) {
		gate.Reset()
		desired := t0.Add(2 * time.Second)
		deadline := t0.Add(5 * time.Minute)

		// Put slot in cooldown, then A reserves wake at t0+2s.
		gate.NoteFailure("p", "m", &failure.ProviderOverloadedError{Status: 503})
		wakeA, ok := gate.ReserveWakeupWithin("p", "m", desired, deadline, true)
		if !ok || !wakeA.Equal(desired) {
			t.Fatalf("A wake=%v ok=%v", wakeA, ok)
		}
		// Peer B succeeds before t0+2s: cooldown clears, but A's live reservation survives!
		gate.NoteSuccess("p", "m")
		if err := gate.Await(t.Context(), "p", "m"); err != nil {
			t.Fatalf("cooldown should be cleared after NoteSuccess: %v", err)
		}
		wakeC, ok := gate.ReserveWakeupWithin("p", "m", desired, deadline, true)
		if !ok || !wakeC.Equal(desired.Add(250*time.Millisecond)) {
			t.Fatalf("C wake=%v ok=%v, want %v (spacing must survive peer NoteSuccess)", wakeC, ok, desired.Add(250*time.Millisecond))
		}
	})
}

func TestRoutingCancellationDuringBackoffDoesNotCancelPeer(t *testing.T) {
	plane := NewUtilityPlane()
	backoffEntered := make(chan struct{})
	peerRunning := make(chan struct{})
	releasePeer := make(chan struct{})

	sched := providerretry.CapacityRetrySchedule{
		WindowMs: 5000, InitialBackoffMs: 1000, MaxBackoffMs: 5000,
	}
	policy := providerretry.ProviderHTTPRetry{
		Statuses: []int{429},
		Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{503}, WaitHeaders: []string{"Retry-After"}},
	}.BindCapacitySchedule(sched).BindClockAndSleep(nil, func(ctx context.Context, _ time.Duration) error {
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
	client := testRoutingWithProvider(t, p, NewCapacityGate(CapacityPolicy{Retry: sched, CooldownMs: 5}))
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
		workCtx, rel, err := plane.acquireLane(t.Context(), p, UtilityClassOverlay)
		if err != nil {
			peerDone <- err
			return
		}
		defer rel()
		close(peerRunning)
		<-releasePeer
		if err := workCtx.Err(); err != nil {
			peerDone <- err
			return
		}
		peerDone <- nil
	}()

	select {
	case <-peerRunning:
	case err := <-peerDone:
		t.Fatalf("peer failed before acquiring lane: %v", err)
	}
	// Cancel the waiting foreground caller; peer must continue unaffected.
	cancelCall()
	if err := testutil.Receive(t, "canceled caller returns", callDone); !errors.Is(err, context.Canceled) {
		close(releasePeer)
		t.Fatalf("canceled caller err = %v, want context.Canceled", err)
	}
	if writes.Load() != 1 {
		close(releasePeer)
		t.Fatalf("writes = %d, want 1", writes.Load())
	}
	close(releasePeer)
	testutil.FailErr(t, "peer must finish unaffected by canceled waiter", testutil.Receive(t, "peer finishes", peerDone))
}

func TestRoutingBlockedInitialLaneRespectsCapacityDeadlineAndKeepsAdmittedStreamAlive(t *testing.T) {
	t.Run("cooldown that fits plus blocked initial lane past expiry returns promptly with zero writes", func(t *testing.T) {
		plane := NewUtilityPlane()
		sched := providerretry.CapacityRetrySchedule{WindowMs: 80, InitialBackoffMs: 10, MaxBackoffMs: 40}
		gate := NewCapacityGate(CapacityPolicy{Retry: sched, CooldownMs: 30})
		gate.NoteFailure("local-lane", "m", &failure.ProviderOverloadedError{Status: 503})

		var writes atomic.Int32
		p := &attemptTestProvider{
			id:           "local-lane",
			singleFlight: true,
			send: func(ctx context.Context) (*http.Response, error) {
				writes.Add(1)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
			},
		}
		client := testRoutingWithProvider(t, p, gate)
		client.plane = plane
		client.registry.SetUtilityPlane(plane)

		// Hold the single-flight foreground lane so initial dispatch admission blocks past the remaining 50ms.
		relHolder, err := plane.acquireForeground(t.Context(), p)
		testutil.FailErr(t, "acquire foreground holder", err)
		defer relHolder()

		_, err = client.Complete(t.Context(), modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		if _, ok := failure.AsProviderOverloaded(err); !ok {
			t.Fatalf("err = %v, want ProviderOverloadedError when blocked initial lane crosses capacity expiry", err)
		}
		if writes.Load() != 0 {
			t.Fatalf("writes = %d, want 0", writes.Load())
		}
	})

	t.Run("stream admitted before capacity expiry stays alive past capacity expiry", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			sched := providerretry.CapacityRetrySchedule{WindowMs: 40, InitialBackoffMs: 10, MaxBackoffMs: 20}
			gate := NewCapacityGate(CapacityPolicy{Retry: sched, CooldownMs: 5})

			chunkReady := make(chan struct{})
			var streamCtxCanceled atomic.Bool
			p := &ctxObservingStreamProvider{
				id: "slow-stream",
				stream: func(streamCtx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
					ch := make(chan modelcall.StreamChunk, 1)
					go func() {
						defer close(ch)
						select {
						case <-streamCtx.Done():
							streamCtxCanceled.Store(true)
							ch <- modelcall.StreamChunk{Err: streamCtx.Err()}
						case <-chunkReady:
							if streamCtx.Err() != nil {
								streamCtxCanceled.Store(true)
								ch <- modelcall.StreamChunk{Err: streamCtx.Err()}
								return
							}
							ch <- modelcall.StreamChunk{Content: "after-capacity-expiry", Done: true}
						}
					}()
					return ch, nil
				},
			}
			client := testRoutingWithProvider(t, p, gate)
			stream, err := client.Stream(t.Context(), modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
			testutil.FailErr(t, "open stream before capacity expiry", err)

			// Advance virtual time deterministically past the 40ms capacity window.
			<-time.After(60 * time.Millisecond)
			synctest.Wait()
			close(chunkReady)
			comp, _, err := modelcall.CollectStream(stream)
			testutil.FailErr(t, "stream must outlive capacity window", err)
			if streamCtxCanceled.Load() {
				t.Fatal("stream context was canceled when capacity window expired")
			}
			if comp.Content != "after-capacity-expiry" {
				t.Fatalf("content = %q, want after-capacity-expiry", comp.Content)
			}
		})
	})

	t.Run("pre-attached empty DeliveryBudget preserves short capacity policy initial-lane bound", func(t *testing.T) {
		sched := providerretry.CapacityRetrySchedule{WindowMs: 50, InitialBackoffMs: 10, MaxBackoffMs: 20}
		gate := NewCapacityGate(CapacityPolicy{Retry: sched, CooldownMs: 20})
		gate.NoteFailure("prebudget-p", "m", &failure.ProviderOverloadedError{Status: 503})

		plane := NewUtilityPlane()
		var writes atomic.Int32
		p := &attemptTestProvider{
			id:           "prebudget-p",
			singleFlight: true,
			policy: providerretry.ProviderHTTPRetry{
				Capacity: &providerretry.ProviderCapacityMapping{Statuses: []int{http.StatusServiceUnavailable}},
			}.BindCapacitySchedule(sched).BindCapacityCoordinator(gate),
			send: func(ctx context.Context) (*http.Response, error) {
				writes.Add(1)
				return &http.Response{StatusCode: 200, Header: http.Header{}, Body: http.NoBody}, nil
			},
		}
		client := testRoutingWithProvider(t, p, gate)
		client.plane = plane
		client.registry.SetUtilityPlane(plane)

		relHolder, err := plane.acquireForeground(t.Context(), p)
		testutil.FailErr(t, "acquire foreground holder", err)
		defer relHolder()

		// Mirror collectPromptStream pre-attaching an unconfigured DeliveryBudget.
		ctx := providerretry.WithDeliveryBudget(t.Context())
		_, err = client.Complete(ctx, modelcall.CompletionRequest{Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hi"}}})
		if _, ok := failure.AsProviderOverloaded(err); !ok {
			t.Fatalf("err = %v, want ProviderOverloadedError on short policy with pre-attached DeliveryBudget", err)
		}
		if writes.Load() != 0 {
			t.Fatalf("writes = %d, want 0", writes.Load())
		}
		if providerretry.RequestDeliveryBudget(ctx, nil).HasUnansweredWrite() {
			t.Fatal("blocked initial lane with zero writes must not mark unanswered write")
		}
	})
}

type ctxObservingStreamProvider struct {
	id     string
	stream func(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error)
}

func (p *ctxObservingStreamProvider) ID() string { return p.id }
func (p *ctxObservingStreamProvider) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: "m"}}
}
func (p *ctxObservingStreamProvider) Profile() providerprofile.Profile {
	return providerprofile.Default()
}
func (p *ctxObservingStreamProvider) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return nil, errors.New("unused")
}
func (p *ctxObservingStreamProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return p.stream(ctx, req)
}
