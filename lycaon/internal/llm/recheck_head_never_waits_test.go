package llm

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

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
