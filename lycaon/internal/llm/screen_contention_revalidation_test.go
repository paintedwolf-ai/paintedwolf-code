package llm

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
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

type headRecheckMarkerKey struct{}

func withHeadRecheckMarker(ctx context.Context) context.Context {
	return context.WithValue(ctx, headRecheckMarkerKey{}, true)
}

func inHeadRecheck(ctx context.Context) bool {
	v, _ := ctx.Value(headRecheckMarkerKey{}).(bool)
	return v
}

// fakeCredentialIndex controls per-project currency and waiting barriers for
// head-of-queue recheck tests without timers or sleeps.
type fakeCredentialIndex struct {
	mu         sync.Mutex
	notCurrent map[string]bool
	waitHook   map[string]func(ctx context.Context) error

	headWaitCalls atomic.Int32
	totalWaits    atomic.Int32
	currentChecks atomic.Int32
}

func newFakeCredentialIndex() *fakeCredentialIndex {
	return &fakeCredentialIndex{
		notCurrent: make(map[string]bool),
		waitHook:   make(map[string]func(ctx context.Context) error),
	}
}

func (f *fakeCredentialIndex) setCurrent(projectID string, current bool) {
	f.mu.Lock()
	f.notCurrent[projectID] = !current
	f.mu.Unlock()
}

func (f *fakeCredentialIndex) setWaitHook(projectID string, hook func(ctx context.Context) error) {
	f.mu.Lock()
	if hook == nil {
		delete(f.waitHook, projectID)
	} else {
		f.waitHook[projectID] = hook
	}
	f.mu.Unlock()
}

func (f *fakeCredentialIndex) evidenceIfCurrent(_ context.Context, projectID, _ string) ([]secretmatch.Remembered, bool, error) {
	f.currentChecks.Add(1)
	f.mu.Lock()
	stale := f.notCurrent[projectID]
	f.mu.Unlock()
	if stale {
		return nil, false, nil
	}
	return nil, true, nil
}

func (f *fakeCredentialIndex) evidenceWait(ctx context.Context, projectID, _ string) ([]secretmatch.Remembered, error) {
	f.totalWaits.Add(1)
	if inHeadRecheck(ctx) {
		f.headWaitCalls.Add(1)
	}
	f.mu.Lock()
	hook := f.waitHook[projectID]
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

type observingRevalidatingScreen struct {
	*ModelSecretScreen

	mu               sync.Mutex
	screenCountByTag map[string]int
	freshnessByTag   map[string][]BasisFreshness
}

func newObservingRevalidatingScreen(t *testing.T, idx *fakeCredentialIndex) *observingRevalidatingScreen {
	t.Helper()
	base := NewModelSecretScreen(modelScreenMatcher(t), nil)
	base.SetManagedSecretEvidence(idx.evidenceWait)
	base.SetManagedSecretEvidenceIfCurrent(idx.evidenceIfCurrent)
	return &observingRevalidatingScreen{
		ModelSecretScreen: base,
		screenCountByTag:  make(map[string]int),
		freshnessByTag:    make(map[string][]BasisFreshness),
	}
}

func requestTag(req modelcall.CompletionRequest) string {
	for _, m := range req.Messages {
		if _, after, ok := strings.Cut(m.Content, "tag:"); ok {
			fields := strings.Fields(after)
			if len(fields) > 0 {
				return fields[0]
			}
		}
	}
	return ""
}

func (s *observingRevalidatingScreen) ScreenWithBasis(
	ctx context.Context,
	destination ScreenDestination,
	policyRev string,
	req modelcall.CompletionRequest,
) (modelcall.CompletionRequest, screenBasis, error) {
	if tag := requestTag(req); tag != "" {
		s.mu.Lock()
		s.screenCountByTag[tag]++
		s.mu.Unlock()
	}
	return s.ModelSecretScreen.ScreenWithBasis(ctx, destination, policyRev, req)
}

func (s *observingRevalidatingScreen) FreshBasis(
	ctx context.Context,
	destination ScreenDestination,
	policyRev string,
	req modelcall.CompletionRequest,
	basis screenBasis,
	allowWait bool,
) BasisFreshness {
	res := s.ModelSecretScreen.FreshBasis(withHeadRecheckMarker(ctx), destination, policyRev, req, basis, allowWait)
	if tag := requestTag(req); tag != "" {
		s.mu.Lock()
		s.freshnessByTag[tag] = append(s.freshnessByTag[tag], res)
		s.mu.Unlock()
	}
	return res
}

func (s *observingRevalidatingScreen) screenCount(tag string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.screenCountByTag[tag]
}

func (s *observingRevalidatingScreen) freshnessHistory(tag string) []BasisFreshness {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.freshnessByTag[tag])
}

func waitForBackgroundQueueLen(t *testing.T, lanes *utilityLanes, key string, want int) {
	t.Helper()
	testutil.WaitFor(t, "background queue length", func() bool {
		lanes.mu.Lock()
		defer lanes.mu.Unlock()
		lane := lanes.lanes[key]
		return lane != nil && len(lane.backgroundQueue) == want
	})
}

func TestRecheckAtHeadBusyIndexDoesNotHoldLane(t *testing.T) {
	idx := newFakeCredentialIndex()
	screen := newObservingRevalidatingScreen(t, idx)

	cEntered := make(chan struct{})
	releaseC := make(chan struct{})
	bDispatched := make(chan struct{})
	var cOnce, bOnce sync.Once

	var orderMu sync.Mutex
	var order []string
	var aDispatches atomic.Int32

	provider := &concurrencyTrackingProvider{
		id:           "ollama",
		singleFlight: true,
		onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			tag := requestTag(req)
			orderMu.Lock()
			order = append(order, tag)
			orderMu.Unlock()
			switch tag {
			case "C":
				cOnce.Do(func() {
					close(cEntered)
					<-releaseC
				})
			case "B":
				bOnce.Do(func() { close(bDispatched) })
			case "A":
				aDispatches.Add(1)
			}
			return okStream(), nil
		},
	}

	reg := newScreenTestRegistry(t, screen, provider)
	plane := NewUtilityPlane()
	policy := newPolicyFixture(t, ModelPolicy{Lite: ModelRef{ProviderID: "ollama", Model: "m"}})
	capKey := modelcall.CapacityKey(provider)

	sumC := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-C", Class: UtilityClassRequested}
	sumA := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-A", Class: UtilityClassRequested}
	sumB := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-B", Class: UtilityClassRequested}

	cDone := make(chan error, 1)
	go func() {
		_, err := sumC.SummarizeRequired(t.Context(), "sys", "tag:C", 32)
		cDone <- err
	}()
	<-cEntered

	aDone := make(chan error, 1)
	go func() {
		_, err := sumA.SummarizeRequired(t.Context(), "sys", "tag:A", 32)
		aDone <- err
	}()
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 1)

	bDone := make(chan error, 1)
	go func() {
		_, err := sumB.SummarizeRequired(t.Context(), "sys", "tag:B", 32)
		bDone <- err
	}()
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 2)

	// Mark A's project index not current and hold A's second screen at a barrier.
	aSecondScreenEntered := make(chan struct{})
	releaseASecondScreen := make(chan struct{})
	var aSecondOnce sync.Once
	idx.setCurrent("proj-A", false)
	idx.setWaitHook("proj-A", func(ctx context.Context) error {
		aSecondOnce.Do(func() { close(aSecondScreenEntered) })
		select {
		case <-releaseASecondScreen:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	// Release C: A must step aside without waiting at the head; B must dispatch
	// while A's second screen is still held at the barrier.
	close(releaseC)
	testutil.FailErr(t, "C finish", <-cDone)
	<-aSecondScreenEntered
	<-bDispatched
	testutil.FailErr(t, "B finish while A second screen held", <-bDone)

	if got := idx.headWaitCalls.Load(); got != 0 {
		t.Fatalf("waiting calls made from head on first pass = %d, want 0", got)
	}
	if aDispatches.Load() != 0 {
		t.Fatalf("A dispatched %d times while second screen was held, want 0", aDispatches.Load())
	}

	// Release A's second screen and mark proj-A current.
	idx.setCurrent("proj-A", true)
	idx.setWaitHook("proj-A", nil)
	close(releaseASecondScreen)
	testutil.FailErr(t, "A finish", <-aDone)

	if got := idx.headWaitCalls.Load(); got != 0 {
		t.Fatalf("waiting calls made from head = %d, want 0", got)
	}
	if got := screen.screenCount("A"); got != 2 {
		t.Fatalf("A screen count = %d, want 2", got)
	}
	if got := screen.screenCount("B"); got != 1 {
		t.Fatalf("B screen count = %d, want 1", got)
	}
	if got := aDispatches.Load(); got != 1 {
		t.Fatalf("A dispatch count = %d, want 1", got)
	}
	if hist := screen.freshnessHistory("A"); !slices.Equal(hist, []BasisFreshness{BasisWouldWait}) {
		t.Fatalf("A freshness history = %v, want [%v]", hist, BasisWouldWait)
	}
	orderMu.Lock()
	gotOrder := slices.Clone(order)
	orderMu.Unlock()
	if !slices.Equal(gotOrder, []string{"C", "B", "A"}) {
		t.Fatalf("dispatch order = %v, want [C B A]", gotOrder)
	}
}

func TestRecheckAtHeadPreservesOrderWithCurrentIndex(t *testing.T) {
	t.Run("arrival order for three waiters", func(t *testing.T) {
		idx := newFakeCredentialIndex()
		screen := newObservingRevalidatingScreen(t, idx)

		holdEntered := make(chan struct{})
		releaseHold := make(chan struct{})
		var holdOnce sync.Once
		var orderMu sync.Mutex
		var order []string

		provider := &concurrencyTrackingProvider{
			id:           "ollama",
			singleFlight: true,
			onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
				tag := requestTag(req)
				orderMu.Lock()
				order = append(order, tag)
				orderMu.Unlock()
				if tag == "hold" {
					holdOnce.Do(func() {
						close(holdEntered)
						<-releaseHold
					})
				}
				return okStream(), nil
			},
		}

		reg := newScreenTestRegistry(t, screen, provider)
		plane := NewUtilityPlane()
		policy := newPolicyFixture(t, ModelPolicy{Lite: ModelRef{ProviderID: "ollama", Model: "m"}})
		capKey := modelcall.CapacityKey(provider)
		sum := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-1", Class: UtilityClassRequested}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := sum.SummarizeRequired(t.Context(), "sys", "tag:hold", 32)
			testutil.FailErr(t, "hold", err)
		}()
		<-holdEntered

		for i, tag := range []string{"w1", "w2", "w3"} {
			wg.Add(1)
			go func(tag string) {
				defer wg.Done()
				_, err := sum.SummarizeRequired(t.Context(), "sys", "tag:"+tag, 32)
				testutil.FailErr(t, tag, err)
			}(tag)
			waitForBackgroundQueueLen(t, plane.lanes, capKey, i+1)
		}

		close(releaseHold)
		wg.Wait()

		orderMu.Lock()
		gotOrder := slices.Clone(order)
		orderMu.Unlock()
		if !slices.Equal(gotOrder, []string{"hold", "w1", "w2", "w3"}) {
			t.Fatalf("dispatch order = %v, want [hold w1 w2 w3]", gotOrder)
		}
		for _, tag := range []string{"w1", "w2", "w3"} {
			if got := screen.screenCount(tag); got != 1 {
				t.Fatalf("%s screen count = %d, want 1", tag, got)
			}
			if hist := screen.freshnessHistory(tag); !slices.Equal(hist, []BasisFreshness{BasisUnchanged}) {
				t.Fatalf("%s freshness history = %v, want [%v]", tag, hist, BasisUnchanged)
			}
		}
		if got := idx.headWaitCalls.Load(); got != 0 {
			t.Fatalf("waiting calls made from head = %d, want 0", got)
		}
	})

	t.Run("foreground waiter after background waiters pins class order", func(t *testing.T) {
		idx := newFakeCredentialIndex()
		screen := newObservingRevalidatingScreen(t, idx)

		holdEntered := make(chan struct{})
		releaseHold := make(chan struct{})
		var holdOnce sync.Once
		var orderMu sync.Mutex
		var order []string

		provider := &concurrencyTrackingProvider{
			id:           "ollama",
			singleFlight: true,
			onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
				tag := requestTag(req)
				orderMu.Lock()
				order = append(order, tag)
				orderMu.Unlock()
				if tag == "hold" {
					holdOnce.Do(func() {
						close(holdEntered)
						<-releaseHold
					})
				}
				return okStream(), nil
			},
		}

		reg := newScreenTestRegistry(t, screen, provider)
		plane := NewUtilityPlane()
		policy := newPolicyFixture(t, ModelPolicy{
			Lite:        ModelRef{ProviderID: "ollama", Model: "m"},
			Coordinator: ModelRef{ProviderID: "ollama", Model: "m"},
		})
		capKey := modelcall.CapacityKey(provider)
		sum := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-bg", Class: UtilityClassRequested}
		fgClient := NewRoutingClient(reg, nil, nil, plane, nil, nil, func(context.Context) (*ModelSelection, error) {
			return &ModelSelection{ProviderID: "ollama", Model: "m"}, nil
		})

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := sum.SummarizeRequired(t.Context(), "sys", "tag:hold", 32)
			testutil.FailErr(t, "hold", err)
		}()
		<-holdEntered

		for i, tag := range []string{"w1", "w2"} {
			wg.Add(1)
			go func(tag string) {
				defer wg.Done()
				_, err := sum.SummarizeRequired(t.Context(), "sys", "tag:"+tag, 32)
				testutil.FailErr(t, tag, err)
			}(tag)
			waitForBackgroundQueueLen(t, plane.lanes, capKey, i+1)
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: "fg-sess", ProjectID: "proj-fg"})
			_, err := fgClient.Complete(ctx, modelcall.CompletionRequest{
				Messages: []api.Message{{Role: api.MessageRoleUser, Content: "tag:fg"}},
			})
			testutil.FailErr(t, "fg", err)
		}()
		awaitForegroundWaiter(t, plane.lanes, capKey)

		close(releaseHold)
		wg.Wait()

		orderMu.Lock()
		gotOrder := slices.Clone(order)
		orderMu.Unlock()
		if !slices.Equal(gotOrder, []string{"hold", "fg", "w1", "w2"}) {
			t.Fatalf("dispatch order = %v, want [hold fg w1 w2]", gotOrder)
		}
		for _, tag := range []string{"fg", "w1", "w2"} {
			if got := screen.screenCount(tag); got != 1 {
				t.Fatalf("%s screen count = %d, want 1", tag, got)
			}
		}
		if got := idx.headWaitCalls.Load(); got != 0 {
			t.Fatalf("waiting calls made from head = %d, want 0", got)
		}
	})
}

func TestRecheckAtHeadLateArrivalDoesNotPassReadyWaiter(t *testing.T) {
	idx := newFakeCredentialIndex()
	screen := newObservingRevalidatingScreen(t, idx)

	bEntered := make(chan struct{})
	releaseB := make(chan struct{})
	var bOnce sync.Once
	var orderMu sync.Mutex
	var order []string

	provider := &concurrencyTrackingProvider{
		id:           "ollama",
		singleFlight: true,
		onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			tag := requestTag(req)
			orderMu.Lock()
			order = append(order, tag)
			orderMu.Unlock()
			if tag == "B" {
				bOnce.Do(func() {
					close(bEntered)
					<-releaseB
				})
			}
			return okStream(), nil
		},
	}

	reg := newScreenTestRegistry(t, screen, provider)
	plane := NewUtilityPlane()
	policy := newPolicyFixture(t, ModelPolicy{Lite: ModelRef{ProviderID: "ollama", Model: "m"}})
	capKey := modelcall.CapacityKey(provider)
	sum := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-1", Class: UtilityClassRequested}

	bDone := make(chan error, 1)
	go func() {
		_, err := sum.SummarizeRequired(t.Context(), "sys", "tag:B", 32)
		bDone <- err
	}()
	<-bEntered

	aDone := make(chan error, 1)
	go func() {
		_, err := sum.SummarizeRequired(t.Context(), "sys", "tag:A", 32)
		aDone <- err
	}()
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 1)

	cDone := make(chan error, 1)
	go func() {
		_, err := sum.SummarizeRequired(t.Context(), "sys", "tag:C", 32)
		cDone <- err
	}()
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 2)

	close(releaseB)
	testutil.FailErr(t, "B finish", <-bDone)
	testutil.FailErr(t, "A finish", <-aDone)
	testutil.FailErr(t, "C finish", <-cDone)

	orderMu.Lock()
	gotOrder := slices.Clone(order)
	orderMu.Unlock()
	if !slices.Equal(gotOrder, []string{"B", "A", "C"}) {
		t.Fatalf("dispatch order = %v, want [B A C]", gotOrder)
	}
	if screen.screenCount("A") != 1 || screen.screenCount("C") != 1 {
		t.Fatalf("screen counts A=%d C=%d, want 1 and 1", screen.screenCount("A"), screen.screenCount("C"))
	}
}

func TestRecheckAtHeadStepsAsideOnceOnly(t *testing.T) {
	idx := newFakeCredentialIndex()
	screen := newObservingRevalidatingScreen(t, idx)

	cEntered := make(chan struct{})
	releaseC := make(chan struct{})
	dEntered := make(chan struct{})
	releaseD := make(chan struct{})
	var cOnce, dOnce sync.Once

	var orderMu sync.Mutex
	var order []string
	var bDispatches atomic.Int32

	provider := &concurrencyTrackingProvider{
		id:           "ollama",
		singleFlight: true,
		onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			tag := requestTag(req)
			orderMu.Lock()
			order = append(order, tag)
			orderMu.Unlock()
			switch tag {
			case "C":
				cOnce.Do(func() {
					close(cEntered)
					<-releaseC
				})
			case "D":
				dOnce.Do(func() {
					close(dEntered)
					<-releaseD
				})
			case "B":
				bDispatches.Add(1)
			}
			return okStream(), nil
		},
	}

	reg := newScreenTestRegistry(t, screen, provider)
	plane := NewUtilityPlane()
	policy := newPolicyFixture(t, ModelPolicy{Lite: ModelRef{ProviderID: "ollama", Model: "m"}})
	capKey := modelcall.CapacityKey(provider)

	sumC := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-C", Class: UtilityClassRequested}
	sumD := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-D", Class: UtilityClassRequested}
	sumA := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-A", Class: UtilityClassRequested}
	sumB := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-B", Class: UtilityClassRequested}

	// Step 1: C holds the lane, A queues behind C.
	cDone := make(chan error, 1)
	go func() {
		_, err := sumC.SummarizeRequired(t.Context(), "sys", "tag:C", 32)
		cDone <- err
	}()
	<-cEntered

	aDone := make(chan error, 1)
	go func() {
		_, err := sumA.SummarizeRequired(t.Context(), "sys", "tag:A", 32)
		aDone <- err
	}()
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 1)

	// Mark A's index not current and hold A's off-queue second screen.
	aSecondScreenEntered := make(chan struct{})
	releaseASecondScreen := make(chan struct{})
	var aSecondOnce sync.Once
	idx.setCurrent("proj-A", false)
	idx.setWaitHook("proj-A", func(ctx context.Context) error {
		aSecondOnce.Do(func() { close(aSecondScreenEntered) })
		select {
		case <-releaseASecondScreen:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	// Release C: A steps aside once and blocks in its second screen outside capacity.
	close(releaseC)
	testutil.FailErr(t, "C finish", <-cDone)
	<-aSecondScreenEntered

	// Step 2: D acquires the lane while A is rescreening off-queue.
	dDone := make(chan error, 1)
	go func() {
		_, err := sumD.SummarizeRequired(t.Context(), "sys", "tag:D", 32)
		dDone <- err
	}()
	<-dEntered

	// Release A's second screen so A rejoins the queue behind D.
	idx.setWaitHook("proj-A", nil)
	close(releaseASecondScreen)
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 1)

	// Queue B behind A.
	bDone := make(chan error, 1)
	go func() {
		_, err := sumB.SummarizeRequired(t.Context(), "sys", "tag:B", 32)
		bDone <- err
	}()
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 2)

	// Step 3: A's index is again not current. Arm a barrier on A's waiting call
	// to prove A waits in place at the head and B does not dispatch before A.
	aHeadWaitEntered := make(chan struct{})
	releaseAHeadWait := make(chan struct{})
	var aHeadWaitOnce sync.Once
	idx.setCurrent("proj-A", false)
	idx.setWaitHook("proj-A", func(ctx context.Context) error {
		aHeadWaitOnce.Do(func() { close(aHeadWaitEntered) })
		select {
		case <-releaseAHeadWait:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	close(releaseD)
	testutil.FailErr(t, "D finish", <-dDone)
	<-aHeadWaitEntered

	if got := bDispatches.Load(); got != 0 {
		t.Fatalf("B dispatched %d times while A waited in place on its second head turn, want 0", got)
	}
	if got := idx.headWaitCalls.Load(); got != 1 {
		t.Fatalf("head wait calls = %d, want 1", got)
	}

	// Index becomes current: A dispatches, then B.
	idx.setCurrent("proj-A", true)
	idx.setWaitHook("proj-A", nil)
	close(releaseAHeadWait)
	testutil.FailErr(t, "A finish", <-aDone)
	testutil.FailErr(t, "B finish", <-bDone)

	orderMu.Lock()
	gotOrder := slices.Clone(order)
	orderMu.Unlock()
	if !slices.Equal(gotOrder, []string{"C", "D", "A", "B"}) {
		t.Fatalf("dispatch order = %v, want [C D A B]", gotOrder)
	}
	if got := screen.screenCount("A"); got != 2 {
		t.Fatalf("A screen count = %d, want 2", got)
	}
	if hist := screen.freshnessHistory("A"); !slices.Equal(hist, []BasisFreshness{BasisWouldWait, BasisUnchanged}) {
		t.Fatalf("A freshness history = %v, want [%v %v]", hist, BasisWouldWait, BasisUnchanged)
	}
}

func TestRecheckAtHeadCancellationDuringSecondScreen(t *testing.T) {
	idx := newFakeCredentialIndex()
	screen := newObservingRevalidatingScreen(t, idx)

	cEntered := make(chan struct{})
	releaseC := make(chan struct{})
	var cOnce sync.Once
	var aDispatches, dDispatches atomic.Int32

	provider := &concurrencyTrackingProvider{
		id:           "ollama",
		singleFlight: true,
		onCall: func(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
			switch requestTag(req) {
			case "C":
				cOnce.Do(func() {
					close(cEntered)
					<-releaseC
				})
			case "A":
				aDispatches.Add(1)
			case "D":
				dDispatches.Add(1)
			}
			return okStream(), nil
		},
	}

	reg := newScreenTestRegistry(t, screen, provider)
	plane := NewUtilityPlane()
	policy := newPolicyFixture(t, ModelPolicy{Lite: ModelRef{ProviderID: "ollama", Model: "m"}})
	capKey := modelcall.CapacityKey(provider)

	sumC := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-C", Class: UtilityClassRequested}
	sumA := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-A", Class: UtilityClassRequested}
	sumD := &RegistrySummarizer{Registry: reg, Policy: policy, Plane: plane, Scope: SettingsScopeGlobal, ProjectID: "proj-D", Class: UtilityClassRequested}

	cDone := make(chan error, 1)
	go func() {
		_, err := sumC.SummarizeRequired(t.Context(), "sys", "tag:C", 32)
		cDone <- err
	}()
	<-cEntered

	aCtx, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	aDone := make(chan error, 1)
	go func() {
		_, err := sumA.SummarizeRequired(aCtx, "sys", "tag:A", 32)
		aDone <- err
	}()
	waitForBackgroundQueueLen(t, plane.lanes, capKey, 1)

	aSecondScreenEntered := make(chan struct{})
	releaseASecondScreen := make(chan struct{})
	var aSecondOnce sync.Once
	idx.setCurrent("proj-A", false)
	idx.setWaitHook("proj-A", func(ctx context.Context) error {
		aSecondOnce.Do(func() { close(aSecondScreenEntered) })
		select {
		case <-releaseASecondScreen:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})

	close(releaseC)
	testutil.FailErr(t, "C finish", <-cDone)
	<-aSecondScreenEntered

	// Cancel A while its second screen is held at the barrier.
	cancelA()
	aErr := <-aDone
	if !errors.Is(aErr, context.Canceled) {
		t.Fatalf("cancelled A err = %v, want context.Canceled", aErr)
	}
	if got := aDispatches.Load(); got != 0 {
		t.Fatalf("cancelled A dispatched %d times, want 0", got)
	}

	// Lane must not be held for A: D dispatches immediately.
	_, err := sumD.SummarizeRequired(t.Context(), "sys", "tag:D", 32)
	testutil.FailErr(t, "D dispatch after A cancelled", err)
	if got := dDispatches.Load(); got != 1 {
		t.Fatalf("D dispatch count = %d, want 1", got)
	}
}
