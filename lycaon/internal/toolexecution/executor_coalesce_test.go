package toolexecution_test

import (
	"github.com/lycaon/lycaon/internal/toolapproval"

	"context"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type coalesceHITL struct {
	mu           sync.Mutex
	requests     int
	checkpointID string
	mintedIDs    []string
	approved     atomic.Bool
	joinedPatch  atomic.Int32
	req          chan struct{}
}

func (m *coalesceHITL) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.requests++
	id := fmt.Sprintf("chk-coalesce-%d", m.requests)
	if m.checkpointID == "" {
		m.checkpointID = id
	}
	m.mintedIDs = append(m.mintedIDs, id)
	select {
	case m.req <- struct{}{}:
	default:
	}
	return &hitl.CheckpointResponse{CheckpointID: id, Status: api.CheckpointStatusPending}, nil
}

func (m *coalesceHITL) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	if m.approved.Load() {
		return &hitl.CheckpointResponse{
			CheckpointID: checkpointID,
			Status:       api.CheckpointStatusApproved,
			Result:       &hitl.DecisionResult{Approved: true},
		}, nil
	}
	return &hitl.CheckpointResponse{CheckpointID: checkpointID, Status: api.CheckpointStatusPending}, nil
}

func (m *coalesceHITL) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (m *coalesceHITL) HasPending(context.Context, string, api.CheckpointKind) (bool, error) {
	return false, nil
}

func (m *coalesceHITL) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (m *coalesceHITL) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (m *coalesceHITL) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (m *coalesceHITL) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (m *coalesceHITL) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (m *coalesceHITL) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	m.joinedPatch.Add(1)
	return nil
}

func (m *coalesceHITL) approve() { m.approved.Store(true) }

// waitJoinedPatch blocks until the joiner's joined_count patch lands — the
// join is asynchronous relative to the mint.
func waitJoinedPatch(t *testing.T, ctx context.Context, mgr *coalesceHITL) {
	t.Helper()
	for mgr.joinedPatch.Load() == 0 {
		if ctx.Err() != nil {
			t.Fatal("timed out waiting for joined_count patch")
		}
		time.Sleep(time.Millisecond)
	}
}

type countingRationale struct {
	n atomic.Int32
}

func (c *countingRationale) Enabled() bool { return true }
func (c *countingRationale) AttachAsync(context.Context, toolapproval.AIRationaleAttachRequest) {
	c.n.Add(1)
}

type failOnceHITL struct {
	mu       sync.Mutex
	attempts int
	approved atomic.Bool
}

func (m *failOnceHITL) RequestCheckpoint(context.Context, hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attempts++
	if m.attempts == 1 {
		return nil, fmt.Errorf("mint failed")
	}
	return &hitl.CheckpointResponse{CheckpointID: "chk-after-abort", Status: api.CheckpointStatusPending}, nil
}

func (m *failOnceHITL) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	if m.approved.Load() {
		return &hitl.CheckpointResponse{
			CheckpointID: checkpointID,
			Status:       api.CheckpointStatusApproved,
			Result:       &hitl.DecisionResult{Approved: true},
		}, nil
	}
	return &hitl.CheckpointResponse{CheckpointID: checkpointID, Status: api.CheckpointStatusPending}, nil
}

func (m *failOnceHITL) ResolveCheckpoint(context.Context, string, string, api.CheckpointKind, *hitl.DecisionResult, *hitl.ContentApplyResolve) (*hitl.CheckpointResponse, error) {
	return nil, nil
}
func (m *failOnceHITL) HasPending(context.Context, string, api.CheckpointKind) (bool, error) {
	return false, nil
}

func (m *failOnceHITL) ListPending(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}
func (m *failOnceHITL) SessionApprovalDenied(context.Context, string) (bool, error) {
	return false, nil
}
func (m *failOnceHITL) OldestPendingCheckpoints(context.Context) (map[string]time.Time, error) {
	return nil, nil
}
func (m *failOnceHITL) PatchPendingToolApprovalAIRationale(context.Context, string, string, string) (bool, error) {
	return false, nil
}
func (m *failOnceHITL) ClearPendingToolApprovalAIRationale(context.Context, string) error {
	return nil
}
func (m *failOnceHITL) PatchPendingToolApprovalJoined(context.Context, string, int, []string, string, string) error {
	return nil
}

func TestExecutorCoalesceIdenticalPendingSharesCheckpoint(t *testing.T) {
	tmp := t.TempDir()
	stageApprovals(t, settings.ApprovalEffectAsk)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("write", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		if err := reviewWriteFixture(ctx, args, tc); err != nil {
			return "", err
		}
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}

	mgr := &coalesceHITL{req: make(chan struct{}, 2)}
	rt := approvalstate.NewToolApprovalCoalesce()
	rationale := &countingRationale{}
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)
	exec := toolexecution.NewExecutor(policy, reg, "implement")
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, gate)
	exec.Approvals.SetToolApprovalCoalesce(rt)
	exec.Approvals.SetAIRationaleAttacher(rationale)

	ctx := t.Context()

	args := map[string]any{"path": "a.txt", "content": "x"}
	tcBase := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: tmp, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1",
			Agent: "implement"},
	}

	type result struct{ err error }
	ch := make(chan result, 2)
	go func() {
		tc := tcBase
		tc.Identity.ToolCallID = "tc-a"
		_, err := exec.Invoke(ctx, "write", args, tc)
		ch <- result{err}
	}()
	go func() {
		tc := tcBase
		tc.Identity.ToolCallID = "tc-b"
		_, err := exec.Invoke(ctx, "write", args, tc)
		ch <- result{err}
	}()

	select {
	case <-mgr.req:
	case <-ctx.Done():
		t.Fatal("timed out waiting for mint")
	}
	// Approve only after the joiner shares the open card; counts are asserted
	// once both waiters return and can no longer change.
	waitJoinedPatch(t, ctx, mgr)
	mgr.approve()
	for i := 0; i < 2; i++ {
		res := <-ch
		if res.err != nil {
			t.Fatalf("waiter %d err = %v", i, res.err)
		}
	}

	mgr.mu.Lock()
	reqs := mgr.requests
	mgr.mu.Unlock()
	if reqs != 1 {
		t.Fatalf("RequestCheckpoint calls = %d want 1", reqs)
	}
	if rationale.n.Load() != 1 {
		t.Fatalf("AttachAsync calls = %d want 1", rationale.n.Load())
	}
}

func TestExecutorCoalesceDifferentArgsMintTwo(t *testing.T) {
	tmp := t.TempDir()
	stageApprovals(t, settings.ApprovalEffectAsk)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("write", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		if err := reviewWriteFixture(ctx, args, tc); err != nil {
			return "", err
		}
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}

	mgr := &coalesceHITL{req: make(chan struct{}, 4)}
	rt := approvalstate.NewToolApprovalCoalesce()
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)
	exec := toolexecution.NewExecutor(policy, reg, "implement")
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, gate)
	exec.Approvals.SetToolApprovalCoalesce(rt)

	ctx := t.Context()
	tcBase := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: tmp, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1",
			Agent: "implement"},
	}

	type invokeResult struct {
		call string
		out  string
		err  error
	}
	done := make(chan invokeResult, 2)
	go func() {
		tc := tcBase
		tc.Identity.ToolCallID = "tc-1"
		out, err := exec.Invoke(ctx, "write", map[string]any{"path": "a.txt", "content": "x"}, tc)
		done <- invokeResult{call: "tc-1", out: out, err: err}
	}()
	go func() {
		tc := tcBase
		tc.Identity.ToolCallID = "tc-2"
		out, err := exec.Invoke(ctx, "write", map[string]any{"path": "b.txt", "content": "x"}, tc)
		done <- invokeResult{call: "tc-2", out: out, err: err}
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-mgr.req:
		case <-ctx.Done():
			t.Fatal("timed out waiting for mints")
		}
	}
	mgr.mu.Lock()
	reqs := mgr.requests
	ids := append([]string(nil), mgr.mintedIDs...)
	mgr.mu.Unlock()
	if reqs != 2 {
		t.Fatalf("RequestCheckpoint calls = %d want 2", reqs)
	}
	if len(ids) != 2 || ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
		t.Fatalf("minted checkpoint IDs = %v, want 2 distinct non-empty IDs", ids)
	}
	mgr.approve()
	for i := 0; i < 2; i++ {
		res := <-done
		if res.err != nil {
			t.Fatalf("Invoke(%s) failed after approval: %v", res.call, res.err)
		}
		if res.out != "ok" {
			t.Fatalf("Invoke(%s) output = %q, want %q", res.call, res.out, "ok")
		}
	}
}

func TestExecutorCoalesceAbortMintAllowsRetry(t *testing.T) {
	tmp := t.TempDir()
	stageApprovals(t, settings.ApprovalEffectAsk)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "approval store", err)
	gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("write", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		if err := reviewWriteFixture(ctx, args, tc); err != nil {
			return "", err
		}
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}

	mgr := &failOnceHITL{}
	rt := approvalstate.NewToolApprovalCoalesce()
	policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), gate)
	exec := toolexecution.NewExecutor(policy, reg, "implement")
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, gate)
	exec.Approvals.SetToolApprovalCoalesce(rt)

	tc := tools.ToolContext{
		Source: tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: tmp, IsPrimary: true}},
			ActiveRootID: "r1"},
		Identity: tools.InvocationIdentity{SessionID: "chat-1",
			ToolCallID: "tc-abort",
			Agent:      "implement"},
	}
	args := map[string]any{"path": "a.txt", "content": "x"}
	_, err = exec.Invoke(context.Background(), "write", args, tc)
	if err == nil {
		t.Fatal("expected mint failure")
	}

	ctx := t.Context()
	done := make(chan error, 1)
	go func() {
		tc2 := tc
		tc2.Identity.ToolCallID = "tc-retry"
		_, err := exec.Invoke(ctx, "write", args, tc2)
		done <- err
	}()
	mgr.approved.Store(true)
	if err := <-done; err != nil {
		t.Fatalf("retry after AbortMint: %v", err)
	}
	mgr.mu.Lock()
	attempts := mgr.attempts
	mgr.mu.Unlock()
	if attempts != 2 {
		t.Fatalf("attempts = %d want 2", attempts)
	}
}

type lateFailFirstHITL struct {
	coalesceHITL
	firstEntered chan struct{}
	releaseFirst chan struct{}
	secondMinted chan struct{}
}

func (m *lateFailFirstHITL) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	m.requests++
	n := m.requests
	m.mu.Unlock()
	if n == 1 {
		close(m.firstEntered)
		<-m.releaseFirst
		return nil, fmt.Errorf("slow first mint failed")
	}
	select {
	case m.secondMinted <- struct{}{}:
	default:
	}
	return &hitl.CheckpointResponse{CheckpointID: "chk-second", Status: api.CheckpointStatusPending}, nil
}

func TestExecutorCoalesceLateFailedMintDoesNotDropSecondCard(t *testing.T) {
	tmp := t.TempDir()
	stageApprovals(t, settings.ApprovalEffectAsk)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "approval store", err)
	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("write", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		if err := reviewWriteFixture(ctx, args, tc); err != nil {
			return "", err
		}
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}

	synctest.Test(t, func(t *testing.T) {
		mgr := &lateFailFirstHITL{
			firstEntered: make(chan struct{}),
			releaseFirst: make(chan struct{}),
			secondMinted: make(chan struct{}, 1),
		}
		rt := approvalstate.NewToolApprovalCoalesce()
		policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), ruleGate)
		exec := toolexecution.NewExecutor(policy, reg, "implement")
		exec.Approvals.SetCheckpointManager(t.Context(), mgr, ruleGate)
		exec.Approvals.SetToolApprovalCoalesce(rt)

		baseTC := tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: tmp, IsPrimary: true}},
				ActiveRootID: "r1",
			},
			Identity: tools.InvocationIdentity{SessionID: "chat-late", Agent: "implement"},
		}
		args := map[string]any{"path": "a.txt", "content": "x"}

		// Ask 1 reserves and blocks in RequestCheckpoint for >10s.
		firstDone := make(chan error, 1)
		go func() {
			tc := baseTC
			tc.Identity.ToolCallID = "tc-1"
			_, err := exec.Invoke(t.Context(), "write", args, tc)
			firstDone <- err
		}()
		<-mgr.firstEntered

		// Ask 2 waits past the 10s abandonment timeout, takes over, and mints chk-second.
		secondDone := make(chan error, 1)
		go func() {
			tc := baseTC
			tc.Identity.ToolCallID = "tc-2"
			_, err := exec.Invoke(t.Context(), "write", args, tc)
			secondDone <- err
		}()
		<-mgr.secondMinted

		// Ask 1 now fails late and calls AbortMint with its stale reservation token.
		close(mgr.releaseFirst)
		if err := <-firstDone; err == nil {
			t.Fatal("expected first ask to fail")
		}
		synctest.Wait()

		// Ask 3 must join Ask 2's chk-second rather than minting a third card.
		thirdDone := make(chan error, 1)
		go func() {
			tc := baseTC
			tc.Identity.ToolCallID = "tc-3"
			_, err := exec.Invoke(t.Context(), "write", args, tc)
			thirdDone <- err
		}()
		synctest.Wait()
		if mgr.joinedPatch.Load() == 0 {
			t.Fatal("third ask did not join second ask's open card")
		}
		mgr.mu.Lock()
		reqs := mgr.requests
		mgr.mu.Unlock()
		if reqs != 2 {
			t.Fatalf("RequestCheckpoint calls = %d, want 2 (first failed + second joined by third)", reqs)
		}

		mgr.approve()
		if err := <-secondDone; err != nil {
			t.Fatalf("second ask failed: %v", err)
		}
		if err := <-thirdDone; err != nil {
			t.Fatalf("third ask failed: %v", err)
		}
	})
}

type slowSuccessFirstHITL struct {
	coalesceHITL
	firstEntered  chan struct{}
	releaseFirst  chan struct{}
	secondMinted  chan struct{}
	firstResolved atomic.Bool
}

func (m *slowSuccessFirstHITL) RequestCheckpoint(_ context.Context, _ hitl.CheckpointRequest) (*hitl.CheckpointResponse, error) {
	m.mu.Lock()
	m.requests++
	n := m.requests
	m.mu.Unlock()
	if n == 1 {
		close(m.firstEntered)
		<-m.releaseFirst
		return &hitl.CheckpointResponse{CheckpointID: "chk-first", Status: api.CheckpointStatusPending}, nil
	}
	select {
	case m.secondMinted <- struct{}{}:
	default:
	}
	return &hitl.CheckpointResponse{CheckpointID: "chk-second", Status: api.CheckpointStatusPending}, nil
}

func (m *slowSuccessFirstHITL) PollCheckpoint(_ context.Context, checkpointID string) (*hitl.CheckpointResponse, error) {
	if checkpointID == "chk-first" && m.firstResolved.Load() {
		return &hitl.CheckpointResponse{
			CheckpointID: checkpointID,
			Status:       api.CheckpointStatusApproved,
			Result:       &hitl.DecisionResult{Approved: true},
		}, nil
	}
	if checkpointID == "chk-second" && m.approved.Load() {
		return &hitl.CheckpointResponse{
			CheckpointID: checkpointID,
			Status:       api.CheckpointStatusApproved,
			Result:       &hitl.DecisionResult{Approved: true},
		}, nil
	}
	return &hitl.CheckpointResponse{CheckpointID: checkpointID, Status: api.CheckpointStatusPending}, nil
}

func TestExecutorCoalesceSlowFirstSuccessDoesNotClearSecondCard(t *testing.T) {
	tmp := t.TempDir()
	stageApprovals(t, settings.ApprovalEffectAsk)
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "approval store", err)
	ruleGate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
	boundary := sandbox.NewBoundary(fixtureSandboxConfig(), fixtureToolProfiles(t))
	reg := tools.NewDefaultRegistry()
	if err := reg.Register("write", func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		if err := reviewWriteFixture(ctx, args, tc); err != nil {
			return "", err
		}
		return "ok", nil
	}); err != nil {
		testutil.FailErr(t, "reg.Register failed", err)
	}

	synctest.Test(t, func(t *testing.T) {
		rt := approvalstate.NewToolApprovalCoalesce()
		mgr := &slowSuccessFirstHITL{
			firstEntered: make(chan struct{}),
			releaseFirst: make(chan struct{}),
			secondMinted: make(chan struct{}, 1),
		}
		policy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), ruleGate)
		exec := toolexecution.NewExecutor(policy, reg, "implement")
		exec.Approvals.SetCheckpointManager(t.Context(), mgr, ruleGate)
		exec.Approvals.SetToolApprovalCoalesce(rt)

		baseTC := tools.ToolContext{
			Source: tools.InvocationSource{
				Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: tmp, IsPrimary: true}},
				ActiveRootID: "r1",
			},
			Identity: tools.InvocationIdentity{SessionID: "chat-slow-ok", Agent: "implement"},
		}
		args := map[string]any{"path": "a.txt", "content": "x"}
		grantKey := hitl.GrantKey(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "write", Args: args},
			Scope:      hitl.ActionScope{ProjectDir: tmp, SessionID: "chat-slow-ok"},
		}).String()

		// Ask 1 reserves and blocks in RequestCheckpoint for >10s before succeeding with chk-first.
		firstDone := make(chan error, 1)
		go func() {
			tc := baseTC
			tc.Identity.ToolCallID = "tc-1"
			_, err := exec.Invoke(t.Context(), "write", args, tc)
			firstDone <- err
		}()
		<-mgr.firstEntered

		// Ask 2 waits past 10s, takes over, and opens chk-second.
		secondDone := make(chan error, 1)
		go func() {
			tc := baseTC
			tc.Identity.ToolCallID = "tc-2"
			_, err := exec.Invoke(t.Context(), "write", args, tc)
			secondDone <- err
		}()
		<-mgr.secondMinted

		// Ask 1 now succeeds late with chk-first, then chk-first is answered (firing checkpoint-scoped ClearPending).
		close(mgr.releaseFirst)
		mgr.firstResolved.Store(true)
		if err := <-firstDone; err != nil {
			t.Fatalf("first ask failed: %v", err)
		}
		rt.ClearPending("chat-slow-ok", grantKey, "chk-first")
		synctest.Wait()

		// Ask 3 must still join Ask 2's open chk-second rather than minting a third card.
		thirdDone := make(chan error, 1)
		go func() {
			tc := baseTC
			tc.Identity.ToolCallID = "tc-3"
			_, err := exec.Invoke(t.Context(), "write", args, tc)
			thirdDone <- err
		}()
		synctest.Wait()
		if mgr.joinedPatch.Load() == 0 {
			t.Fatal("third ask did not join second ask's open card after chk-first settled")
		}
		mgr.mu.Lock()
		reqs := mgr.requests
		mgr.mu.Unlock()
		if reqs != 2 {
			t.Fatalf("RequestCheckpoint calls = %d, want 2 (chk-first + chk-second joined by third)", reqs)
		}

		mgr.approve()
		if err := <-secondDone; err != nil {
			t.Fatalf("second ask failed: %v", err)
		}
		if err := <-thirdDone; err != nil {
			t.Fatalf("third ask failed: %v", err)
		}
	})
}

func TestExecutorNetworkCoalesceCrossWorkerRootSession(t *testing.T) {
	mgr := &coalesceHITL{req: make(chan struct{}, 2)}
	rt := approvalstate.NewToolApprovalCoalesce()
	exec := toolexecution.NewExecutor(nil, tools.NewDefaultRegistry(), "implement")
	exec.Approvals.SetCheckpointManager(t.Context(), mgr, nil)
	exec.Approvals.SetToolApprovalCoalesce(rt)

	ctx := t.Context()

	type out struct{ ok bool }
	ch := make(chan out, 2)
	go func() {
		ok := exec.ResolveEgressForTest(ctx, confine.EgressCommand{
			SessionID: "worker-a", RootSessionID: "coord-1", ToolCallID: "tc-a",
		}, "api.example.com")
		ch <- out{ok}
	}()
	go func() {
		ok := exec.ResolveEgressForTest(ctx, confine.EgressCommand{
			SessionID: "worker-b", RootSessionID: "coord-1", ToolCallID: "tc-b",
		}, "api.example.com")
		ch <- out{ok}
	}()

	select {
	case <-mgr.req:
	case <-ctx.Done():
		t.Fatal("timed out waiting for network mint")
	}
	waitJoinedPatch(t, ctx, mgr)
	mgr.approve()
	mgr.mu.Lock()
	reqs := mgr.requests
	mgr.mu.Unlock()
	if reqs != 1 {
		t.Fatalf("network RequestCheckpoint calls = %d want 1 (cross-worker RootSessionID)", reqs)
	}
	for i := 0; i < 2; i++ {
		if !(<-ch).ok {
			t.Fatalf("waiter %d denied", i)
		}
	}
}

func TestExactLeaseSilencesDetection(t *testing.T) {
	tmp := t.TempDir()
	store, err := settings.NewApprovalStoreAt(filepath.Join(tmp, "global.yaml"))
	testutil.FailErr(t, "approval store", err)
	approvals := settings.NewRuleApprovalGate(store, settings.Sources{Detections: func() settings.DetectionSource {
		return stubDetSource{
			ok: true,
			match: hitl.DetectionMatch{
				PackID: "p", RuleID: "r", RuleTitle: "t", Level: "critical",
				External: true, Unrecoverable: true, Tagged: true,
			},
		}
	}})
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "aws s3 rm --recursive s3://x"},
		},
		Scope: hitl.ActionScope{
			ProjectDir: tmp,
			SessionID:  "chat",
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.Contained{FSJailed: true, Egress: hitl.ContainedEgressProxy, Roots: []string{tmp}},
		},
	}
	offer := hitl.ExactActionSetOfferAtScope(action, []string{hitl.GrantKey(action).String()}, hitl.ApprovalGrantScopeChat)
	_, err = approvals.ApplyGrant(offer.Grant)
	testutil.FailErr(t, "ApplyGrant", err)
	res, err := approvals.Evaluate(context.Background(), action)
	testutil.FailErr(t, "Evaluate", err)
	if res == nil || res.Required() {
		t.Fatalf("exact-action lease must silence detection, got %+v", res)
	}
}

type stubDetSource struct {
	match hitl.DetectionMatch
	ok    bool
}

func (s stubDetSource) ActionMatches(hitl.ProposedAction, gate.Posture) []hitl.ActionDetection {
	if !s.ok {
		return nil
	}
	return []hitl.ActionDetection{{DetectionMatch: s.match}}
}

func (s stubDetSource) Escalates(match hitl.DetectionMatch, posture gate.Posture) bool {
	switch match.Level {
	case "high", "critical":
		return true
	case "medium":
		return posture == gate.PostureStrict
	default:
		return false
	}
}

func (m *coalesceHITL) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (m *failOnceHITL) ListPendingForParent(context.Context, string, *api.CheckpointKind) ([]api.CheckpointEvent, error) {
	return nil, nil
}

func (m *coalesceHITL) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}

func (m *failOnceHITL) ApprovalReviewSuppressed(context.Context, string, string) (bool, error) {
	return false, nil
}
