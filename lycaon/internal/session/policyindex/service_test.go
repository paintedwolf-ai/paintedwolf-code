package policyindex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/observability"
)

// Concurrent warms of one session's shared state collapse into a single
// filesystem walk, with every caller observing its result.
func TestEnsureAgentsMDStateCollapsesConcurrentWarmsForSharedState(t *testing.T) {
	const sid = "sess-agents-md-race"
	const workspacePath = "/workspace/does-not-matter"

	m := &Service{}
	m.cache.Store(sid, &governance.AgentsMDSessionState{RootPath: workspacePath})

	var calls int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	built := []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}
	m.listIndex = func(_ context.Context, root string) ([]governance.ResolvedAgentsMD, error) {
		if root != workspacePath {
			t.Errorf("listIndex called with root %q, want %q", root, workspacePath)
		}
		if atomic.AddInt32(&calls, 1) == 1 {
			entered <- struct{}{}
			<-release
		}
		return built, nil
	}

	const n = 5
	results := make([]*governance.AgentsMDSessionState, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = m.ensureState(t.Context(), sid, workspacePath)
		}(i)
	}

	<-entered
	close(release)
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("listIndex called %d times, want 1 (concurrent warms must collapse)", got)
	}
	for i, state := range results {
		index := state.Snapshot()
		if len(index) != 1 || index[0].Path != "AGENTS.md" {
			t.Errorf("goroutine %d: got index %+v, want the single built entry", i, index)
		}
	}
}

func TestEnsureStateAtomicOwnerWaiterJoinAndCancellation(t *testing.T) {
	var logBuf bytes.Buffer
	var logMu sync.Mutex
	keepJoined := make(chan struct{})
	cancelJoined := make(chan struct{})
	// Waiters are known to have joined once their wait span is entered.
	joined := &waitEnteredHandler{
		Handler: observability.NewRedactingHandler(slog.NewJSONHandler(&lockedLogWriter{mu: &logMu, buf: &logBuf}, &slog.HandlerOptions{Level: slog.LevelDebug})),
		signals: map[string]chan struct{}{"call-pol-waiter-keep": keepJoined, "call-pol-waiter-cancel": cancelJoined},
		closed:  map[string]bool{},
		mu:      &sync.Mutex{},
	}
	prev := slog.Default()
	slog.SetDefault(slog.New(joined))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const sid = "sess-policy-join"
	const root = "/workspace/policy-join-fixture"

	m := &Service{}
	entered := make(chan struct{})
	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	defer releaseOnce()
	var calls atomic.Int32
	m.listIndex = func(context.Context, string) ([]governance.ResolvedAgentsMD, error) {
		n := calls.Add(1)
		if n == 1 {
			close(entered)
			<-release
			return nil, errors.New("transient index error")
		}
		return []governance.ResolvedAgentsMD{{Path: "AGENTS.md"}}, nil
	}

	ownerCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: sid, CallID: "call-pol-owner", Role: observability.CallRoleUtility, Purpose: "policy_warm",
	})
	ownerDone := make(chan *governance.AgentsMDSessionState, 1)
	go func() { ownerDone <- m.ensureState(ownerCtx, sid, root) }()
	<-entered

	// Two concurrent waiters join the exact same inflight build (job_seq=1).
	keepCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: sid, TurnID: "turn-pol-1", AttemptID: "att-pol-1", CallID: "call-pol-waiter-keep", Role: observability.CallRoleCoordinator,
	})
	cancelBase, cancelWaiter := context.WithCancel(observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: sid, TurnID: "turn-pol-2", AttemptID: "att-pol-2", CallID: "call-pol-waiter-cancel", Role: observability.CallRoleCoordinator,
	}))
	defer cancelWaiter()

	keepDone := make(chan *governance.AgentsMDSessionState, 1)
	cancelDone := make(chan *governance.AgentsMDSessionState, 1)
	go func() { keepDone <- m.ensureState(keepCtx, sid, root) }()
	go func() { cancelDone <- m.ensureState(cancelBase, sid, root) }()
	<-keepJoined
	<-cancelJoined

	// Cancel one waiter while the shared build is still held.
	cancelWaiter()
	<-cancelDone

	// Release the first build (returns error); owner and surviving waiter both finish.
	releaseOnce()
	<-ownerDone
	<-keepDone
	if calls.Load() != 1 {
		t.Fatalf("first episode listIndex calls = %d, want 1", calls.Load())
	}

	// Retry after error must start job_seq=2 and succeed.
	retryCtx := observability.WithCallIdentity(t.Context(), observability.CallIdentity{
		SessionID: sid, CallID: "call-pol-retry", Role: observability.CallRoleCoordinator,
	})
	retryState := m.ensureState(retryCtx, sid, root)
	if len(retryState.Snapshot()) != 1 || calls.Load() != 2 {
		t.Fatalf("retry state=%+v calls=%d, want 1 entry and 2 calls", retryState.Snapshot(), calls.Load())
	}

	logMu.Lock()
	raw := logBuf.String()
	logMu.Unlock()
	var sawCanceledWaiter, sawFailedWaiter, sawFailedBuild, sawRetryBuild bool
	for _, line := range strings.Split(strings.TrimSpace(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.Contains(line, root) {
			t.Fatalf("policyindex log leaked raw workspace path: %s", line)
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log line: %v", err)
		}
		if rec["msg"] != "host phase" {
			continue
		}
		if rec["phase"] == "policy_index_wait" && rec["call_id"] == "call-pol-waiter-cancel" && rec["state"] == string(observability.PhaseStateCanceled) && rec["owner_job_seq"] == float64(1) && rec["owner_call_id"] == "call-pol-owner" {
			sawCanceledWaiter = true
		}
		if rec["phase"] == "policy_index_wait" && rec["call_id"] == "call-pol-waiter-keep" && rec["state"] == string(observability.PhaseStateFailed) && rec["owner_job_seq"] == float64(1) && rec["owner_call_id"] == "call-pol-owner" {
			sawFailedWaiter = true
		}
		if rec["phase"] == "policy_index_build" && rec["job_seq"] == float64(1) && rec["state"] == string(observability.PhaseStateFailed) {
			sawFailedBuild = true
		}
		if rec["phase"] == "policy_index_build" && rec["job_seq"] == float64(2) && rec["state"] == string(observability.PhaseStateCompleted) {
			sawRetryBuild = true
		}
	}
	if !sawCanceledWaiter || !sawFailedWaiter || !sawFailedBuild || !sawRetryBuild {
		t.Fatalf("missing expected policy phase records: canceledWaiter=%v failedWaiter=%v failedBuild=%v retryBuild=%v",
			sawCanceledWaiter, sawFailedWaiter, sawFailedBuild, sawRetryBuild)
	}
}

// waitEnteredHandler signals when a named call enters a policy index wait as
// a waiter on another call's build.
type waitEnteredHandler struct {
	slog.Handler
	mu      *sync.Mutex
	signals map[string]chan struct{}
	closed  map[string]bool
}

func (h *waitEnteredHandler) Handle(ctx context.Context, rec slog.Record) error {
	attrs := map[string]string{}
	rec.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	if attrs["phase"] == observability.PhasePolicyIndexWait.String() && attrs["state"] == string(observability.PhaseStateEntered) && attrs["wait_mode"] == "waiter" {
		h.mu.Lock()
		if ch := h.signals[attrs["call_id"]]; ch != nil && !h.closed[attrs["call_id"]] {
			h.closed[attrs["call_id"]] = true
			close(ch)
		}
		h.mu.Unlock()
	}
	return h.Handler.Handle(ctx, rec)
}

func (h *waitEnteredHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &waitEnteredHandler{Handler: h.Handler.WithAttrs(attrs), mu: h.mu, signals: h.signals, closed: h.closed}
}

func (h *waitEnteredHandler) WithGroup(name string) slog.Handler {
	return &waitEnteredHandler{Handler: h.Handler.WithGroup(name), mu: h.mu, signals: h.signals, closed: h.closed}
}

type lockedLogWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

// Concurrent SetIndex/Snapshot on a shared state are race-free.
func TestAgentsMDSessionStateSnapshotSetConcurrentSafe(t *testing.T) {
	state := &governance.AgentsMDSessionState{RootPath: "/workspace"}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			state.SetIndex([]governance.ResolvedAgentsMD{{Path: "AGENTS.md"}})
			_ = state.Snapshot()
		}(i)
	}
	wg.Wait()
	index := state.Snapshot()
	if len(index) != 1 {
		t.Fatalf("got %d index entries, want 1", len(index))
	}
}

func TestAgentsMDIndexCachesEmptyResultAndRetriesFailure(t *testing.T) {
	m := &Service{}
	calls := 0
	m.listIndex = func(context.Context, string) ([]governance.ResolvedAgentsMD, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("walk unavailable")
		}
		return nil, nil
	}
	first := m.ensureState(t.Context(), "session", "/root")
	if first.Indexed() {
		t.Fatal("failed walk became authoritative")
	}
	second := m.ensureState(t.Context(), "session", "/root")
	if first != second || !second.Indexed() {
		t.Fatal("empty index was not retained")
	}
	m.ensureState(t.Context(), "session", "/root")
	if calls != 2 {
		t.Fatalf("empty workspace was walked again: %d calls", calls)
	}
	m.ensureState(t.Context(), "session", "/different-root")
	if calls != 3 {
		t.Fatal("root change reused another workspace index")
	}
	m.Forget("session")
	m.ensureState(t.Context(), "session", "/different-root")
	if calls != 4 {
		t.Fatal("session invalidation retained index")
	}
}
