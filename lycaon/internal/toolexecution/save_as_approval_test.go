package toolexecution

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestSaveAsNormalizedDestinationWiredIntoApprovalGrantAuditAndConflicts(t *testing.T) {
	scratchDir := t.TempDir()
	tc := tools.ToolContext{
		Invocation: tools.Invocation{ID: "inv-approval-1"},
		Identity:   tools.InvocationIdentity{SessionID: "sess-1", ProjectID: "proj-1"},
		Host:       tools.InvocationHost{SessionScratchDir: scratchDir},
	}

	args := map[string]any{
		"url":     "https://docs.example.test/spec",
		"save_as": "@scratch/./sub/spec.txt",
	}

	// 1. Pre-invoke file extraction & canonical resolution carry normalized @scratch/sub/spec.txt.
	files := filesFromArgs("fetch_url", args)
	if !slices.Contains(files, "@scratch/sub/spec.txt") {
		t.Fatalf("filesFromArgs missing normalized save_as target: %v", files)
	}
	resolved := ResolvedApprovalFiles("fetch_url", args, tc)
	wantAbs := fspath.CanonicalPath(filepath.Join(scratchDir, "sub", "spec.txt"))
	if !slices.Contains(resolved, wantAbs) {
		t.Fatalf("ResolvedApprovalFiles = %v, want %q", resolved, wantAbs)
	}

	// 2. NativePathTargets marks the normalized destination as Write=true for approval/grant/audit.
	targets := nativePathTargetsFromArgs("fetch_url", args)
	if !slices.Contains(targets, hitl.NativePathTarget{Path: "@scratch/sub/spec.txt", Write: true}) {
		t.Fatalf("nativePathTargetsFromArgs missing write target: %+v", targets)
	}

	// 3. Pre-invoke PolicyContext -> ProposedAction carries Files, ResolvedFiles,
	// NativePathTargets (Write=true), and SessionScratchRoot before execution.
	b := &Boundary{}
	eval := b.preInvokePolicyContext("fetch_url", "implementer", args, tc, confine.Request{
		SessionScratchRoot: scratchDir,
	})
	action := proposedActionFromPolicy(eval)
	if !slices.Contains(action.Invocation.Files, "@scratch/sub/spec.txt") {
		t.Fatalf("ProposedAction.Invocation.Files missing normalized save_as: %v", action.Invocation.Files)
	}
	if !slices.Contains(action.Invocation.ResolvedFiles, wantAbs) {
		t.Fatalf("ProposedAction.Invocation.ResolvedFiles missing canonical host path: %v", action.Invocation.ResolvedFiles)
	}
	if !slices.Contains(action.Invocation.NativePathTargets, hitl.NativePathTarget{Path: "@scratch/sub/spec.txt", Write: true}) {
		t.Fatalf("ProposedAction.Invocation.NativePathTargets missing write target: %+v", action.Invocation.NativePathTargets)
	}

	// 4. Conflict planning serializes sibling calls targeting the same normalized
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
