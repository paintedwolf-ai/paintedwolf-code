package toolexecution_test

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
)

type recordingAuthzLedger struct {
	mu      sync.Mutex
	denied  []authzledger.ToolDeniedRecord
	capRecs []authzledger.CapabilityRecord
}

func (r *recordingAuthzLedger) AppendToolDenied(_ context.Context, rec authzledger.ToolDeniedRecord) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.denied = append(r.denied, rec)
}

func (r *recordingAuthzLedger) AppendCapabilityRecord(_ context.Context, rec authzledger.CapabilityRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.capRecs = append(r.capRecs, rec)
	return nil
}

func (r *recordingAuthzLedger) AppendDirectIPLifecycle(context.Context, authzledger.DirectIPLifecycleRecord) {
}

func (r *recordingAuthzLedger) AppendMediatedEndpoint(context.Context, authzledger.MediatedEndpointRecord) {
}

type saveAsRecordingGate struct {
	countingApprovalGate
	mu          sync.Mutex
	seenActions []hitl.ProposedAction
	deny        bool
	askOnce     bool
	grantedKeys map[string]bool
}

func (g *saveAsRecordingGate) Evaluate(_ context.Context, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.seenActions = append(g.seenActions, action)
	if g.deny {
		return &hitl.ApprovalResult{
			Decision: hitl.ApprovalDeny,
			Reason:   "save_as scratch target denied by rule",
		}, nil
	}
	if g.askOnce {
		if g.grantedKeys[hitl.GrantKey(action)] {
			return &hitl.ApprovalResult{Decision: hitl.ApprovalAllow}, nil
		}
		return &hitl.ApprovalResult{
			Decision: hitl.ApprovalAsk,
			Reason:   "save_as scratch target requires approval",
		}, nil
	}
	return &hitl.ApprovalResult{Decision: hitl.ApprovalAllow}, nil
}

func (g *saveAsRecordingGate) GrantCovers(action hitl.ProposedAction) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.grantedKeys[hitl.GrantKey(action)]
}

func TestSaveAsNormalizedDestinationReachesRealApprovalGrantAuditAndConflicts(t *testing.T) {
	projectDir := t.TempDir()
	scratchDir := t.TempDir()
	wantAbs := fspath.CanonicalPath(filepath.Join(scratchDir, "sub", "spec.txt"))

	boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
		ID:    "implement",
		Tools: map[string]bool{"fetch_url": true},
	}})

	var producerCalls atomic.Int32
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register fetch_url", reg.Register("fetch_url", func(_ context.Context, args map[string]any, _ tools.ToolContext) (string, error) {
		producerCalls.Add(1)
		return "ok", nil
	}))

	args := map[string]any{
		"url":     "https://docs.example.test/spec",
		"save_as": "@scratch/./sub/spec.txt",
	}
	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-approval-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-1", ProjectID: "proj-1", Agent: "implement"},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{{ID: "r1", Label: "root", Path: projectDir, IsPrimary: true}},
			ActiveRootID: "r1",
		},
		Host: tools.InvocationHost{SessionScratchDir: scratchDir},
	}

	// 1. Real pre-invoke DENY path: ApprovalGate receives normalized @scratch/sub/spec.txt
	// (Files, canonical ResolvedFiles, Write=true NativePathTargets), producer is NEVER
	// invoked, and real authzledger.Recorder receives ToolDeniedRecord with normalized Files!
	denyGate := &saveAsRecordingGate{deny: true}
	denyAudit := &recordingAuthzLedger{}
	denyPolicy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), denyGate)
	denyExec := toolexecution.NewExecutor(denyPolicy, reg, "implement")
	denyExec.Approvals.SetAuthzRecorder(denyAudit)

	_, err := denyExec.Invoke(context.Background(), "fetch_url", args, tc)
	if err == nil {
		t.Fatalf("expected pre-invoke denial from real ApprovalGate")
	}
	if producerCalls.Load() != 0 {
		t.Fatalf("denied call invoked producer %d times, want 0", producerCalls.Load())
	}
	if len(denyGate.seenActions) == 0 {
		t.Fatalf("real ApprovalGate never received ProposedAction")
	}
	seen := denyGate.seenActions[0]
	if !slices.Contains(seen.Invocation.Files, "@scratch/sub/spec.txt") {
		t.Fatalf("ApprovalGate ProposedAction.Invocation.Files = %v, want @scratch/sub/spec.txt", seen.Invocation.Files)
	}
	if !slices.Contains(seen.Invocation.ResolvedFiles, wantAbs) {
		t.Fatalf("ApprovalGate ProposedAction.Invocation.ResolvedFiles = %v, want %q", seen.Invocation.ResolvedFiles, wantAbs)
	}
	if !slices.Contains(seen.Invocation.NativePathTargets, hitl.NativePathTarget{Path: "@scratch/sub/spec.txt", Write: true}) {
		t.Fatalf("ApprovalGate ProposedAction.Invocation.NativePathTargets = %+v, want write @scratch/sub/spec.txt", seen.Invocation.NativePathTargets)
	}
	if len(denyAudit.denied) == 0 || !slices.Contains(denyAudit.denied[0].Files, "@scratch/sub/spec.txt") {
		t.Fatalf("real authzledger.Recorder did not record normalized save_as destination on denial: %+v", denyAudit.denied)
	}

	// 2. Real pre-invoke ASK -> CheckpointManager -> GRANT path: CheckpointManager
	// receives ProposedAction carrying normalized @scratch/sub/spec.txt (Write=true),
	// and once approved with a grant keyed on that normalized action, execution succeeds!
	askGate := &saveAsRecordingGate{
		askOnce:     true,
		grantedKeys: make(map[string]bool),
	}
	mgr := &asyncHITL{requested: make(chan struct{}, 1)}
	askPolicy := toolexecution.NewApprovalPolicyEngine(toolprofiles.NewProfilePolicyEngine(boundary), askGate)
	askExec := toolexecution.NewExecutor(askPolicy, reg, "implement")
	askExec.Approvals.SetCheckpointManager(t.Context(), mgr, askGate)

	ctx := t.Context()
	type invokeRes struct {
		out string
		err error
	}
	ch := make(chan invokeRes, 1)
	go func() {
		out, invokeErr := askExec.Invoke(ctx, "fetch_url", args, tc)
		ch <- invokeRes{out, invokeErr}
	}()

	select {
	case <-mgr.requested:
		if mgr.request.ProposedAction == nil {
			t.Fatalf("CheckpointManager received nil ProposedAction")
		}
		pa := *mgr.request.ProposedAction
		if !slices.Contains(pa.Invocation.Files, "@scratch/sub/spec.txt") ||
			!slices.Contains(pa.Invocation.ResolvedFiles, wantAbs) ||
			!slices.Contains(pa.Invocation.NativePathTargets, hitl.NativePathTarget{Path: "@scratch/sub/spec.txt", Write: true}) {
			t.Fatalf("CheckpointManager ProposedAction missing normalized save_as target: %+v", pa.Invocation)
		}
		askGate.mu.Lock()
		askGate.grantedKeys[hitl.GrantKey(pa)] = true
		askGate.mu.Unlock()
		mgr.approve()
	case <-ctx.Done():
		t.Fatal("timed out waiting for checkpoint approval request")
	}

	res := <-ch
	testutil.FailErr(t, "approved save_as invoke", res.err)
	if res.out != "ok" || producerCalls.Load() != 1 {
		t.Fatalf("unexpected approved execution result: out=%q calls=%d", res.out, producerCalls.Load())
	}

	// 3. Conflict planning serializes sibling calls targeting the same normalized
	// save_as destination (or writing a destination read by a sibling), while
	// allowing distinct destinations to run in parallel.
	shared := toolcontract.Contract{Batch: toolcontract.BatchShared}
	if toolcontract.BatchGroupableCalls(
		"fetch_url", map[string]any{"url": "https://a.test", "save_as": "sub/spec.txt"}, shared,
		"fetch_url", map[string]any{"url": "https://b.test", "save_as": "@scratch/./sub/spec.txt"}, shared,
	) {
		t.Fatalf("BatchGroupableCalls must serialize sibling calls with the same normalized save_as destination")
	}
	if toolcontract.BatchGroupableCalls(
		"fetch_url", map[string]any{"url": "https://a.test", "save_as": "sub/spec.txt"}, shared,
		"read", map[string]any{"path": "@scratch/sub/spec.txt"}, shared,
	) {
		t.Fatalf("BatchGroupableCalls must serialize save_as writer with sibling reader of same scratch path")
	}
	if !toolcontract.BatchGroupableCalls(
		"fetch_url", map[string]any{"url": "https://a.test", "save_as": "a.txt"}, shared,
		"fetch_url", map[string]any{"url": "https://b.test", "save_as": "b.txt"}, shared,
	) {
		t.Fatalf("BatchGroupableCalls should allow distinct normalized save_as destinations")
	}
}
