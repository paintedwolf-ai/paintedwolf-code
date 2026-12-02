package llm

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestContendedWaitRevalidatesAndRescreensChangedEvidence(t *testing.T) {
	const rotatedSecret = "rotated-contended-secret-77889900"

	bInProvider := make(chan struct{})
	releaseB := make(chan struct{})
	var bOnce sync.Once

	provider := &concurrencyTrackingProvider{
		id:           "ollama",
		singleFlight: true,
		onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			if strings.Contains(req.Messages[len(req.Messages)-1].Content, "from-B") {
				bOnce.Do(func() {
					close(bInProvider)
					<-releaseB
				})
			}
			return okStream(), nil
		},
	}

	var evidenceMu sync.Mutex
	var rotated bool
	screen := NewModelSecretScreen(modelScreenMatcher(t), nil)
	screen.SetManagedSecretEvidence(func(_ context.Context, projectID, _ string) ([]secretmatch.Remembered, error) {
		evidenceMu.Lock()
		active := rotated
		evidenceMu.Unlock()
		if projectID == "proj-A" && active {
			return []secretmatch.Remembered{{
				Secret: rotatedSecret, Name: "ROTATED", RuleID: secretmatch.ManagedRuleID,
				Reference: "{{paintedwolf-secret:rotated-ref}}", NonDisclosable: true,
			}}, nil
		}
		return nil, nil
	})

	reg := newScreenTestRegistry(t, screen, provider)
	plane := NewUtilityPlane()
	policy := newPolicyFixture(t, ModelPolicy{Lite: ModelRef{ProviderID: "ollama", Model: "m"}})

	sumB := &RegistrySummarizer{
		Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal,
		ProjectID: "proj-B", Class: UtilityClassRequested,
	}
	sumA := &RegistrySummarizer{
		Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal,
		ProjectID: "proj-A", Class: UtilityClassRequested,
	}

	bDone := make(chan error, 1)
	go func() {
		_, err := sumB.SummarizeRequired(t.Context(), "sys", "from-B", 32)
		bDone <- err
	}()
	<-bInProvider

	aDone := make(chan error, 1)
	go func() {
		_, err := sumA.SummarizeRequired(t.Context(), "sys", "payload "+rotatedSecret, 32)
		aDone <- err
	}()
	testutil.WaitFor(t, "proj-A queued on single-flight lane", func() bool {
		plane.lanes.mu.Lock()
		defer plane.lanes.mu.Unlock()
		lane := plane.lanes.lanes[modelcall.CapacityKey(provider)]
		return lane != nil && len(lane.backgroundQueue) == 1
	})

	// Rotate Project A's evidence while A is waiting on capacity, then release B.
	evidenceMu.Lock()
	rotated = true
	evidenceMu.Unlock()
	close(releaseB)

	testutil.FailErr(t, "proj-B finish", <-bDone)
	testutil.FailErr(t, "proj-A finish after rescreen", <-aDone)

	if provider.peakFlight.Load() > 1 {
		t.Fatalf("peak concurrency = %d, want 1", provider.peakFlight.Load())
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if len(provider.received) != 2 {
		t.Fatalf("provider calls = %d, want 2", len(provider.received))
	}
	var sb strings.Builder
	for _, m := range provider.received[1].Messages {
		sb.WriteString(m.Content)
		sb.WriteByte('\n')
	}
	sentA := sb.String()
	exposure.Absent(t, sentA, rotatedSecret)
	if !strings.Contains(sentA, "{{paintedwolf-secret:rotated-ref}}") {
		t.Fatalf("expected substituted reference after rescreen, got %q", sentA)
	}
}

func TestUnchangedContentionAvoidsRescreenAndPreservesForegroundAndFIFOOrder(t *testing.T) {
	bInProvider := make(chan struct{})
	releaseB := make(chan struct{})
	var bOnce sync.Once
	var orderMu sync.Mutex
	var order []string

	provider := &concurrencyTrackingProvider{
		id:           "ollama",
		singleFlight: true,
		onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			var sb strings.Builder
			for _, m := range req.Messages {
				sb.WriteString(m.Content)
				sb.WriteByte('\n')
			}
			msg := sb.String()
			for _, tag := range []string{"hold", "w1", "w2", "fg"} {
				if strings.Contains(msg, "tag:"+tag) {
					orderMu.Lock()
					order = append(order, tag)
					orderMu.Unlock()
				}
			}
			if strings.Contains(msg, "tag:hold") {
				bOnce.Do(func() {
					close(bInProvider)
					<-releaseB
				})
			}
			return okStream(), nil
		},
	}

	var askCount atomic.Int32
	screen := NewModelSecretScreen(modelScreenMatcher(t), func(_ context.Context, _ secretmatch.Alert) (secretmatch.Resolution, error) {
		askCount.Add(1)
		return secretmatch.Resolution{Decision: secretmatch.SendRedacted}, nil
	})
	reg := newScreenTestRegistry(t, screen, provider)
	plane := NewUtilityPlane()
	policy := newPolicyFixture(t, ModelPolicy{
		Lite:        ModelRef{ProviderID: "ollama", Model: "m"},
		Coordinator: ModelRef{ProviderID: "ollama", Model: "m"},
	})
	sum := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, Class: UtilityClassRequested}
	fgClient := NewRoutingClient(reg, nil, nil, plane, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "ollama", Model: "m"}, nil
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := sum.SummarizeRequired(t.Context(), "s", "tag:hold", 32)
		testutil.FailErr(t, "hold", err)
	}()
	<-bInProvider

	// Enqueue w1 (carrying a shape-detected secret) then w2 in FIFO background order, then fg.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := sum.SummarizeRequired(t.Context(), "s", "tag:w1 "+modelScreenGitHubToken, 32)
		testutil.FailErr(t, "w1", err)
	}()
	testutil.WaitFor(t, "w1 queued", func() bool {
		plane.lanes.mu.Lock()
		defer plane.lanes.mu.Unlock()
		lane := plane.lanes.lanes[modelcall.CapacityKey(provider)]
		return lane != nil && len(lane.backgroundQueue) == 1
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := sum.SummarizeRequired(t.Context(), "s", "tag:w2", 32)
		testutil.FailErr(t, "w2", err)
	}()
	testutil.WaitFor(t, "w2 queued", func() bool {
		plane.lanes.mu.Lock()
		defer plane.lanes.mu.Unlock()
		lane := plane.lanes.lanes[modelcall.CapacityKey(provider)]
		return lane != nil && len(lane.backgroundQueue) == 2
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: "fg-sess", ProjectID: "proj-fg"})
		_, err := fgClient.Complete(ctx, modelcall.CompletionRequest{
			Messages: []api.Message{{Role: api.MessageRoleUser, Content: "tag:fg"}},
		})
		testutil.FailErr(t, "fg", err)
	}()
	awaitForegroundWaiter(t, plane.lanes, modelcall.CapacityKey(provider))

	close(releaseB)
	wg.Wait()

	if askCount.Load() != 1 {
		t.Fatalf("ask called %d times across unchanged contention, want 1", askCount.Load())
	}
	orderMu.Lock()
	gotOrder := slices.Clone(order)
	orderMu.Unlock()
	if !slices.Equal(gotOrder, []string{"hold", "fg", "w1", "w2"}) {
		t.Fatalf("dispatch order = %v, want [hold fg w1 w2]", gotOrder)
	}
}

func TestProtectedRefusalCancellationAndOverloadAccounting(t *testing.T) {
	lite := &concurrencyTrackingProvider{id: "ollama-lite", singleFlight: true}
	coord := &concurrencyTrackingProvider{id: "cloud-coord", singleFlight: false}

	screen := NewModelSecretScreen(modelScreenMatcher(t), func(_ context.Context, _ secretmatch.Alert) (secretmatch.Resolution, error) {
		return secretmatch.Resolution{Decision: secretmatch.Withhold, Guidance: "keep local"}, nil
	})
	reg := newScreenTestRegistry(t, screen, lite, coord)
	plane := NewUtilityPlane()
	ledger := &receiptLedgerTracker{}
	policy := newPolicyFixture(t, ModelPolicy{
		Lite:        ModelRef{ProviderID: "ollama-lite", Model: "m"},
		Coordinator: ModelRef{ProviderID: "cloud-coord", Model: "m"},
	})
	sum := &RegistrySummarizer{
		Registry: reg, Policy: policy, Plane: plane, Cost: ledger,
		Scope: SettingsScopeGlobal, Purpose: "file_briefing", Class: UtilityClassRequested,
	}

	// Streaming protected refusal never falls through to blocking Summarize or coordinator fallback,
	// voids the receipt (zero billable generation), and keeps Ollama healthy.
	_, err := sum.SummarizeStream(t.Context(), "sys", "secret "+modelScreenGitHubToken, 64, nil)
	if !errors.Is(err, ErrModelRequestSecretWithheld) {
		t.Fatalf("SummarizeStream err = %v, want withheld", err)
	}
	if lite.calls.Load() != 0 || coord.calls.Load() != 0 {
		t.Fatalf("provider calls on withheld request: lite=%d coord=%d, want 0", lite.calls.Load(), coord.calls.Load())
	}
	if !slices.Equal(ledger.ops, []string{"begin", "void"}) {
		t.Fatalf("ledger ops = %v, want [begin void]", ledger.ops)
	}
	if plane.Snapshot().State != SlotReady {
		t.Fatal("protected refusal marked local slot unhealthy")
	}

	// Cancellation during queueing releases priority cleanly, voids receipt, and leaves slot healthy.
	holdRel, err := plane.acquireForeground(t.Context(), lite)
	testutil.FailErr(t, "hold foreground", err)
	ledger.ops = nil
	qCtx, qCancel := context.WithCancel(t.Context())
	defer qCancel()
	qDone := make(chan error, 1)
	go func() {
		_, err := sum.SummarizeRequired(qCtx, "sys", "clean text", 64)
		qDone <- err
	}()
	testutil.WaitFor(t, "requested utility waiter enqueued", func() bool {
		plane.lanes.mu.Lock()
		defer plane.lanes.mu.Unlock()
		lane := plane.lanes.lanes[modelcall.CapacityKey(lite)]
		return lane != nil && len(lane.backgroundQueue) == 1
	})
	qCancel()
	qErr := <-qDone
	if !errors.Is(qErr, context.Canceled) {
		t.Fatalf("queue cancel err = %v, want Canceled", qErr)
	}
	holdRel()
	if !slices.Equal(ledger.ops, []string{"begin", "void"}) {
		t.Fatalf("queue cancel ledger ops = %v, want [begin void]", ledger.ops)
	}
	if plane.Snapshot().State != SlotReady {
		t.Fatal("queue cancellation marked local slot unhealthy")
	}

	// Overload hold retry releases single-flight capacity during backoff so ready utility calls proceed.
	var attempts atomic.Int32
	var eventsMu sync.Mutex
	var events []string
	recordEvent := func(ev string) {
		eventsMu.Lock()
		events = append(events, ev)
		eventsMu.Unlock()
	}
	holdEntered := make(chan struct{})
	releaseHold := make(chan struct{})

	overloaded := &concurrencyTrackingProvider{
		id:           "ollama-retry",
		singleFlight: true,
		onCall: func(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			if attempts.Add(1) == 1 {
				recordEvent("attempt1")
				return nil, &failure.ProviderOverloadedError{ProviderID: "ollama-retry", Status: 503, Detail: "busy"}
			}
			recordEvent("attempt2")
			return okStream(), nil
		},
	}
	testutil.FailErr(t, "register retry provider", reg.Register(overloaded))
	capPolicy := testCapacityPolicy()
	capPolicy.HoldMax = 1
	capPolicy.HoldWaitMs = []int{1}
	capPolicy.HoldMaxWaitMs = 1
	gate := NewCapacityGate(capPolicy)
	gate.wait = func(ctx context.Context, _ time.Duration) error {
		close(holdEntered)
		select {
		case <-releaseHold:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	client := NewRoutingClient(reg, nil, nil, plane, gate, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "ollama-retry", Model: "m"}, nil
	})
	retryDone := make(chan error, 1)
	go func() {
		_, cErr := client.Complete(t.Context(), modelcall.CompletionRequest{
			Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
		})
		retryDone <- cErr
	}()
	<-holdEntered
	_, relDuringBackoff, laneErr := plane.acquireLane(t.Context(), overloaded, UtilityClassOverlay)
	testutil.FailErr(t, "overlay acquires during overload hold backoff", laneErr)
	recordEvent("peer_acquired")
	relDuringBackoff()
	recordEvent("peer_released")
	close(releaseHold)
	testutil.FailErr(t, "retry Complete", <-retryDone)
	if attempts.Load() != 2 {
		t.Fatalf("provider attempts = %d, want 2", attempts.Load())
	}
	eventsMu.Lock()
	gotEvents := slices.Clone(events)
	eventsMu.Unlock()
	wantEvents := []string{"attempt1", "peer_acquired", "peer_released", "attempt2"}
	if !slices.Equal(gotEvents, wantEvents) {
		t.Fatalf("overload hold event order = %v, want %v", gotEvents, wantEvents)
	}
}

func laneClaimCount(plane *UtilityPlane, p modelcall.Provider) uint64 {
	plane.lanes.mu.Lock()
	defer plane.lanes.mu.Unlock()
	lane := plane.lanes.lanes[modelcall.CapacityKey(p)]
	if lane == nil {
		return 0
	}
	return lane.generation
}

func registerProviderWithRetryEntry(t *testing.T, reg *Registry, p modelcall.Provider, retry providerretry.ProviderHTTPRetry) {
	t.Helper()
	testutil.FailErr(t, "register "+p.ID(), reg.Register(p))
	reg.mutationMu.Lock()
	defer reg.mutationMu.Unlock()
	cur := reg.snapshot.Load()
	entries := cur.cloneEntries()
	entries[p.ID()] = CatalogEntry{ID: p.ID(), HTTPRetry: retry}
	reg.publishSnapshot(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:        cur.cloneProviders(),
		Entries:          entries,
		CredentialValues: cur.cloneCredentialValues(),
		CredentialStored: cur.cloneCredentialStored(),
		DefaultID:        cur.defaultID,
		Configured:       cur.cloneConfigured(),
		Readiness:        cur.cloneReadiness(),
		Observations:     cur.cloneObservations(),
	}))
}

func invokeAdmitted(ctx context.Context, p modelcall.Provider, req modelcall.CompletionRequest, adm *callAdmission, useStream bool) error {
	if !useStream {
		_, err := completeWithAdmission(ctx, p, req, adm)
		return err
	}
	ch, err := streamWithAdmission(ctx, p, req, adm)
	if err != nil {
		return err
	}
	_, _, err = modelcall.CollectStream(ch)
	return err
}

func TestDispatchAdmissionRefusedBeforeDispatch(t *testing.T) {
	for _, useStream := range []bool{false, true} {
		mode := "complete"
		if useStream {
			mode = "stream"
		}
		t.Run(mode+"/screen_refusal", func(t *testing.T) {
			driver := &concurrencyTrackingProvider{id: "ollama-refuse", singleFlight: true}
			screen := NewModelSecretScreen(modelScreenMatcher(t), func(_ context.Context, _ secretmatch.Alert) (secretmatch.Resolution, error) {
				return secretmatch.Resolution{Decision: secretmatch.Withhold, Guidance: "keep local"}, nil
			})
			reg := newScreenTestRegistry(t, screen, driver)
			plane := NewUtilityPlane()
			reg.SetUtilityPlane(plane)
			decorated, err := reg.Get(driver.ID())
			testutil.FailErr(t, "get decorated", err)

			var dispatches atomic.Int32
			ctx := WithDispatchObserver(t.Context(), func() { dispatches.Add(1) })
			adm := &callAdmission{
				plane:        plane,
				capacityKey:  modelcall.CapacityKey(decorated),
				singleFlight: true,
				foreground:   true,
			}
			req := modelcall.CompletionRequest{
				Model:    "m",
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "secret " + modelScreenGitHubToken}},
			}
			err = invokeAdmitted(ctx, decorated, req, adm, useStream)
			if !errors.Is(err, ErrModelRequestSecretWithheld) {
				t.Fatalf("err = %v, want %v", err, ErrModelRequestSecretWithheld)
			}
			if driver.calls.Load() != 0 {
				t.Fatalf("driver calls = %d, want 0", driver.calls.Load())
			}
			if adm.Dispatched() || dispatches.Load() != 0 {
				t.Fatalf("dispatched = %t (observer=%d), want false (0)", adm.Dispatched(), dispatches.Load())
			}
			if got := laneClaimCount(plane, decorated); got != 0 {
				t.Fatalf("lane claims = %d, want 0", got)
			}
			if plane.Snapshot().State != SlotReady {
				t.Fatalf("slot state = %v, want %v", plane.Snapshot().State, SlotReady)
			}
		})

		t.Run(mode+"/canceled_while_queued", func(t *testing.T) {
			driver := &concurrencyTrackingProvider{id: "ollama-cancel", singleFlight: true}
			reg := newScreenTestRegistry(t, NewModelSecretScreen(modelScreenMatcher(t), nil), driver)
			plane := NewUtilityPlane()
			reg.SetUtilityPlane(plane)
			decorated, err := reg.Get(driver.ID())
			testutil.FailErr(t, "get decorated", err)

			releaseLane, err := plane.acquireForeground(t.Context(), decorated)
			testutil.FailErr(t, "hold lane", err)
			defer releaseLane()

			var dispatches atomic.Int32
			callCtx, cancel := context.WithCancel(WithDispatchObserver(t.Context(), func() { dispatches.Add(1) }))
			defer cancel()
			adm := &callAdmission{
				plane:        plane,
				capacityKey:  modelcall.CapacityKey(decorated),
				singleFlight: true,
				foreground:   true,
			}
			done := make(chan error, 1)
			go func() {
				done <- invokeAdmitted(callCtx, decorated, modelcall.CompletionRequest{
					Model:    "m",
					Messages: []api.Message{{Role: api.MessageRoleUser, Content: "clean"}},
				}, adm, useStream)
			}()
			awaitForegroundWaiter(t, plane.lanes, modelcall.CapacityKey(decorated))
			cancel()

			err = <-done
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want %v", err, context.Canceled)
			}
			if driver.calls.Load() != 0 {
				t.Fatalf("driver calls = %d, want 0", driver.calls.Load())
			}
			if adm.Dispatched() || dispatches.Load() != 0 {
				t.Fatalf("dispatched = %t (observer=%d), want false (0)", adm.Dispatched(), dispatches.Load())
			}
			if plane.Snapshot().State != SlotReady {
				t.Fatalf("slot state = %v, want %v", plane.Snapshot().State, SlotReady)
			}
		})
	}
}

func TestDispatchAdmissionOneCallOneAttempt(t *testing.T) {
	for _, useStream := range []bool{false, true} {
		mode := "complete"
		if useStream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			driver := &concurrencyTrackingProvider{id: "ollama-one", singleFlight: true}
			reg := newScreenTestRegistry(t, NewModelSecretScreen(modelScreenMatcher(t), nil), driver)
			plane := NewUtilityPlane()
			reg.SetUtilityPlane(plane)
			decorated, err := reg.Get(driver.ID())
			testutil.FailErr(t, "get decorated", err)

			var dispatches atomic.Int32
			ctx := WithDispatchObserver(t.Context(), func() { dispatches.Add(1) })
			adm := &callAdmission{
				plane:        plane,
				capacityKey:  modelcall.CapacityKey(decorated),
				singleFlight: true,
				foreground:   true,
			}
			err = invokeAdmitted(ctx, decorated, modelcall.CompletionRequest{
				Model:    "m",
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
			}, adm, useStream)
			testutil.FailErr(t, mode+" call", err)

			if got := laneClaimCount(plane, decorated); got != 1 {
				t.Fatalf("lane claims = %d, want 1", got)
			}
			if !adm.Dispatched() || dispatches.Load() != 1 {
				t.Fatalf("dispatched = %t (observer=%d), want true (1)", adm.Dispatched(), dispatches.Load())
			}
			if driver.calls.Load() != 1 {
				t.Fatalf("driver calls = %d, want 1", driver.calls.Load())
			}
		})
	}
}

func TestDispatchAdmissionOneCallSeveralAttempts(t *testing.T) {
	for _, useStream := range []bool{false, true} {
		mode := "complete"
		if useStream {
			mode = "stream"
		}
		t.Run(mode, func(t *testing.T) {
			var attempts atomic.Int32
			driver := &concurrencyTrackingProvider{
				id:           "ollama-retry-attempts",
				singleFlight: true,
				onCall: func(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
					if attempts.Add(1) == 1 {
						return nil, failure.InterruptedResponse(ctx, "ollama-retry-attempts", "m", io.ErrUnexpectedEOF)
					}
					return okStream(), nil
				},
			}
			reg := newScreenTestRegistry(t, NewModelSecretScreen(modelScreenMatcher(t), nil))
			registerProviderWithRetryEntry(t, reg, driver, retryInterruptedOncePolicy())
			plane := NewUtilityPlane()
			reg.SetUtilityPlane(plane)
			decorated, err := reg.Get(driver.ID())
			testutil.FailErr(t, "get decorated", err)

			var dispatches atomic.Int32
			var observedRetries atomic.Int32
			ctx := WithDispatchObserver(t.Context(), func() { dispatches.Add(1) })
			ctx = providerretry.WithRetryObserver(ctx, func(a providerretry.RetryAttempt) {
				if a.Reason == providerretry.RetryReasonInterrupted {
					observedRetries.Add(1)
				}
			})
			adm := &callAdmission{
				plane:        plane,
				capacityKey:  modelcall.CapacityKey(decorated),
				singleFlight: true,
				foreground:   true,
			}
			err = invokeAdmitted(ctx, decorated, modelcall.CompletionRequest{
				Model:    "m",
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
			}, adm, useStream)
			testutil.FailErr(t, mode+" retrying call", err)

			if !adm.Dispatched() || dispatches.Load() != 1 {
				t.Fatalf("dispatched = %t (observer=%d), want true (1)", adm.Dispatched(), dispatches.Load())
			}
			if driver.calls.Load() != 2 {
				t.Fatalf("driver calls = %d, want 2", driver.calls.Load())
			}
			if attempts.Load() != 2 || observedRetries.Load() != 1 {
				t.Fatalf("attempts = %d (retries observed=%d), want 2 (1)", attempts.Load(), observedRetries.Load())
			}
			if got := laneClaimCount(plane, decorated); got != 1 {
				t.Fatalf("lane claims = %d, want 1", got)
			}
		})
	}
}

type admissionSpyProvider struct {
	modelcall.Provider
	seen             atomic.Pointer[callAdmission]
	dispatchedBefore atomic.Bool
	dispatchedAfter  atomic.Bool
}

func (s *admissionSpyProvider) completeAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (*modelcall.Completion, error) {
	s.seen.Store(adm)
	s.dispatchedBefore.Store(adm.Dispatched())
	out, err := completeWithAdmission(ctx, s.Provider, req, adm)
	s.dispatchedAfter.Store(adm.Dispatched())
	return out, err
}

func (s *admissionSpyProvider) streamAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error) {
	s.seen.Store(adm)
	s.dispatchedBefore.Store(adm.Dispatched())
	ch, err := streamWithAdmission(ctx, s.Provider, req, adm)
	s.dispatchedAfter.Store(adm.Dispatched())
	return ch, err
}

func attachAdmissionSpy(t *testing.T, decorated modelcall.Provider) *admissionSpyProvider {
	t.Helper()
	lp, ok := decorated.(*lifecycleProvider)
	if !ok {
		t.Fatalf("decorated provider type = %T, want *lifecycleProvider", decorated)
	}
	tp, ok := lp.Provider.(*thinkingPolicyProvider)
	if !ok {
		t.Fatalf("lifecycle inner type = %T, want *thinkingPolicyProvider", lp.Provider)
	}
	sp, ok := tp.Provider.(*secretScreenedProvider)
	if !ok {
		t.Fatalf("thinking inner type = %T, want *secretScreenedProvider", tp.Provider)
	}
	spy := &admissionSpyProvider{Provider: sp.inner}
	sp.inner = spy
	return spy
}

func TestDispatchAdmissionNoAdmissionAttachedWaitsForLane(t *testing.T) {
	for _, tc := range []struct {
		name       string
		observeSpy bool
		call       func(ctx context.Context, reg *Registry, p modelcall.Provider, req modelcall.CompletionRequest) error
	}{
		{
			name:       "complete",
			observeSpy: true,
			call: func(ctx context.Context, _ *Registry, p modelcall.Provider, req modelcall.CompletionRequest) error {
				_, err := p.Complete(ctx, req)
				return err
			},
		},
		{
			name:       "stream",
			observeSpy: true,
			call: func(ctx context.Context, _ *Registry, p modelcall.Provider, req modelcall.CompletionRequest) error {
				ch, err := p.Stream(ctx, req)
				if err != nil {
					return err
				}
				_, _, err = modelcall.CollectStream(ch)
				return err
			},
		},
		{
			name: "stream_with_selection",
			call: func(ctx context.Context, reg *Registry, p modelcall.Provider, req modelcall.CompletionRequest) error {
				ch, err := reg.StreamWithSelection(ctx, &ModelSelection{ProviderID: p.ID(), Model: req.Model}, req)
				if err != nil {
					return err
				}
				_, _, err = modelcall.CollectStream(ch)
				return err
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reachedDriver := make(chan struct{})
			driver := &concurrencyTrackingProvider{
				id:           "ollama-plain-" + tc.name,
				singleFlight: true,
				onCall: func(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
					close(reachedDriver)
					return okStream(), nil
				},
			}
			reg := newScreenTestRegistry(t, NewModelSecretScreen(modelScreenMatcher(t), nil), driver)
			plane := NewUtilityPlane()
			reg.SetUtilityPlane(plane)
			decorated, err := reg.Get(driver.ID())
			testutil.FailErr(t, "get decorated", err)

			var spy *admissionSpyProvider
			if tc.observeSpy {
				spy = attachAdmissionSpy(t, decorated)
			}

			releaseLane, err := plane.acquireForeground(t.Context(), decorated)
			testutil.FailErr(t, "hold lane", err)

			done := make(chan error, 1)
			go func() {
				done <- tc.call(t.Context(), reg, decorated, modelcall.CompletionRequest{
					Model:    "m",
					Messages: []api.Message{{Role: api.MessageRoleUser, Content: "plain call"}},
				})
			}()

			// Wait until the unadmitted call is queued on the foreground lane.
			awaitForegroundWaiter(t, plane.lanes, modelcall.CapacityKey(decorated))
			select {
			case <-reachedDriver:
				t.Fatal("unadmitted call reached driver while lane was held")
			default:
			}
			if driver.calls.Load() != 0 {
				t.Fatalf("driver calls while lane held = %d, want 0", driver.calls.Load())
			}
			if spy != nil && spy.seen.Load() != nil {
				t.Fatal("effective admission crossed into dispatch before lane release")
			}

			releaseLane()
			<-reachedDriver
			testutil.FailErr(t, tc.name+" after release", <-done)
			if driver.calls.Load() != 1 {
				t.Fatalf("driver calls after release = %d, want 1", driver.calls.Load())
			}
			if got := laneClaimCount(plane, decorated); got != 2 {
				t.Fatalf("lane claims = %d, want 2 (holder + plain call)", got)
			}
			if spy != nil {
				effective := spy.seen.Load()
				if effective == nil {
					t.Fatal("expected non-nil effective admission forwarded to dispatch")
				}
				if effective.plane != plane || !effective.foreground || !effective.singleFlight || effective.capacityKey != modelcall.CapacityKey(decorated) {
					t.Fatalf("unexpected effective admission identity: planeMatch=%t foreground=%t singleFlight=%t key=%q want=%q",
						effective.plane == plane, effective.foreground, effective.singleFlight, effective.capacityKey, modelcall.CapacityKey(decorated))
				}
				if spy.dispatchedBefore.Load() {
					t.Fatal("effective admission was already marked dispatched before dispatchContext")
				}
				if !spy.dispatchedAfter.Load() || !effective.Dispatched() {
					t.Fatal("effective admission was not marked dispatched by dispatchContext")
				}
			}
		})
	}
}
