package pythonevidence

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestGroundedFindingRequiresNativeRangeAndRevalidatesOnRevisionBump(t *testing.T) {
	ledger := NewExecutionLedger(ExecutionRecord{
		ExecutionID:    "exec-gf-1",
		CallID:         "call-gf-1",
		SessionID:      "sess-1",
		Actor:          "coordinator",
		View:           "main",
		Surface:        "python",
		RuntimeImageID: "cpython-wasi-3.12@sha256:abc",
	}, nil, fixedClock())

	target := pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    "root-1",
		RelPath:   "internal/auth/check.go",
	}
	rev1 := pythondocuments.DocumentRevision{DocumentID: "doc-auth", DocumentRevision: "rev-1", DiskSHA256: "sha256:aaa"}
	rev2 := pythondocuments.DocumentRevision{DocumentID: "doc-auth", DocumentRevision: "rev-2", DiskSHA256: "sha256:bbb"}

	err := ledger.RecordDocumentRead(pythondocuments.DocumentReadRecord{
		ExecutionID: "exec-gf-1", OperationID: "op-read-auth", Target: target, Revision: rev1, BytesDeliveredToGuest: 512,
	}, "op-sys-read", 1, nil, nil)
	testutil.FailErr(t, "RecordDocumentRead", err)
	ledger.RecordScreenedModelOutput("internal/auth/check.go:40-48: missing nil check")

	hint := DiscoveryHint{ExecutionID: "exec-gf-1", Target: target, StartLine: 40, EndLine: 48, Symbol: "VerifyToken"}

	res1 := CheckGroundedFinding(hint, ledger, rev1)
	if res1.Grounded || res1.NeedsRevalidation {
		t.Fatalf("expected ungrounded before native range delivery, got %+v", res1)
	}

	err = ledger.RecordNativeSourceRange(NativeSourceRangeFact{
		Target: target, Revision: rev1, StartLine: 35, EndLine: 55, HostHandle: "handle-read-001",
	})
	testutil.FailErr(t, "RecordNativeSourceRange", err)

	res2 := CheckGroundedFinding(hint, ledger, rev1)
	if !res2.Grounded || res2.NeedsRevalidation || res2.Delivery == nil || res2.Delivery.HostHandle != "handle-read-001" {
		t.Fatalf("expected grounded finding at matching revision, got %+v", res2)
	}

	res3 := CheckGroundedFinding(hint, ledger, rev2)
	if res3.Grounded || !res3.NeedsRevalidation {
		t.Fatalf("expected Grounded=false and NeedsRevalidation=true after revision bump, got %+v", res3)
	}
}

func TestReachableSurfaceFromRequestDerivesFromFrozenToolReach(t *testing.T) {
	reqOffered := toolreach.Offered([]string{"command", "read"})
	sOffered := ReachableSurfaceFromRequest(reqOffered, false, "external -- python3 -m pytest")
	if !sOffered.BundledPythonStageOffered || !sOffered.CommandOffered || !sOffered.NativeReadOffered || !sOffered.ProjectRunnerAvailable {
		t.Fatalf("unexpected offered surface: %+v", sOffered)
	}

	reqLoadable := toolreach.Freeze(
		[]string{"request_tools"},
		toolsurface.Compile([]string{"request_tools"}, []string{"command"}),
	)
	sLoadable := ReachableSurfaceFromRequest(reqLoadable, false, "")
	if sLoadable.BundledPythonStageOffered || !sLoadable.RequestToolsAvailable || !slices.Equal(sLoadable.RequestableTools, []string{"command"}) {
		t.Fatalf("unexpected loadable surface: %+v", sLoadable)
	}

	// Read-only posture suppresses external project runner even when command is offered.
	sReadOnly := ReachableSurfaceFromRequest(reqOffered, true, "external -- python3 -m pytest")
	if !sReadOnly.ReadOnly || sReadOnly.ProjectRunnerAvailable || sReadOnly.ProjectRunnerCommand != "" {
		t.Fatalf("read-only surface must suppress project runner: %+v", sReadOnly)
	}
}

func TestOARRecoveryFactsSchemaAndReachability(t *testing.T) {
	stopCtx := RecoveryStopContext{
		PolicyCode:            StopPythonToolRequired,
		InitiatingTool:        "command",
		StoppedOperationID:    "op-cmd-1",
		StoppedOperation:      "python3 script.py",
		PriorCompletedEffects: 2,
	}

	// 1. Eligible bundled Python stage on command + admitted project runner.
	f1 := BuildOARRecoveryFacts(ReachableSurface{
		BundledPythonStageOffered: true,
		CommandOffered:            true,
		ProjectRunnerAvailable:    true,
		ProjectRunnerCommand:      "external -- python3 -m pytest",
	}, stopCtx)
	if f1.NoRecoveryRoute || f1.ReachableBundledPythonStage == nil || f1.AdmittedExternalRunner == nil {
		t.Fatalf("expected bundled python command stage + admitted external runner, got %+v", f1)
	}
	if f1.ReachableBundledPythonStage.Tool != "command" ||
		!slices.Equal(f1.ReachableBundledPythonStage.ModeArgs, []string{"command", "python_runtime"}) ||
		!slices.Equal(f1.ReachableBundledPythonStage.OptionalArgs, []string{"cwd"}) {
		t.Fatalf("bundled python stage call form must target command schema, got %+v", f1.ReachableBundledPythonStage)
	}

	// 2. Command NOT offered, requestable via request_tools(need="command").
	f2 := BuildOARRecoveryFacts(ReachableSurface{
		BundledPythonStageOffered: false,
		CommandOffered:            false,
		RequestToolsAvailable:     true,
		RequestableTools:          []string{"command"},
	}, stopCtx)
	if f2.NoRecoveryRoute || f2.ReachableBundledPythonStage != nil || f2.RequestableNeed == nil {
		t.Fatalf("expected requestable_need only, got %+v", f2)
	}
	if f2.RequestableNeed.Tool != "request_tools" || f2.RequestableNeed.Need != "command" {
		t.Fatalf("request_tools must request command, got %+v", f2.RequestableNeed)
	}
	if f2.AdmittedExternalRunner != nil {
		t.Fatalf("must never emit an external runner when command is unavailable, got %+v", f2.AdmittedExternalRunner)
	}

	// 3. Completely unavailable surface -> NoRecoveryRoute=true, preserves prior effects.
	f3 := BuildOARRecoveryFacts(ReachableSurface{}, stopCtx)
	if !f3.NoRecoveryRoute || f3.PriorEffects != 2 || f3.ReachableBundledPythonStage != nil || f3.RequestableNeed != nil || f3.AdmittedExternalRunner != nil {
		t.Fatalf("expected NoRecoveryRoute with prior effects preserved, got %+v", f3)
	}

	// 4. Read-only surface must NEVER emit external runner or mutating retry.
	f4 := BuildOARRecoveryFacts(ReachableSurface{
		BundledPythonStageOffered: true,
		CommandOffered:            true,
		ProjectRunnerAvailable:    true,
		ProjectRunnerCommand:      "external -- python3 -m pytest",
		NativeReadOffered:         true,
		ReadOnly:                  true,
	}, RecoveryStopContext{
		PolicyCode:            pythonruntime.StopEffectNotAllowed,
		InitiatingTool:        "command",
		StoppedOperationID:    "op-write-1",
		PriorCompletedEffects: 1,
		Target:                "src/app.py",
	})
	if f4.AdmittedExternalRunner != nil || f4.ReachableBundledPythonStage != nil || f4.ReachableNativeRead == nil {
		t.Fatalf("read-only surface must only expose native read, got %+v", f4)
	}

	// 5. Held operation suppresses new recovery routes and preserves historical initiating tool identity.
	f5 := BuildOARRecoveryFacts(ReachableSurface{
		BundledPythonStageOffered: true,
		CommandOffered:            true,
	}, RecoveryStopContext{
		PolicyCode:      StopHTTPHostDenied,
		InitiatingTool:  "python",
		RuntimeKind:     RuntimeKindPortablePython,
		HeldOperationID: "op-held-1",
	})
	if f5.NoRecoveryRoute || f5.PendingHeldOperationID != "op-held-1" || f5.InitiatingTool != "python" || f5.ReachableBundledPythonStage != nil {
		t.Fatalf("held operation must preserve historical identity and suppress routes, got %+v", f5)
	}
}

// CheckGroundedFinding verifies that a Python-emitted discovery hint is backed
// by a bounded native source range delivery bound to currentRevision.
// Guest reads and screened stdout NEVER satisfy grounding. If the document
// revision changed after delivery, Grounded is false and NeedsRevalidation is true.
func CheckGroundedFinding(
	hint DiscoveryHint,
	ledger *ExecutionLedger,
	currentRevision pythondocuments.DocumentRevision,
) GroundedFindingCheckResult {
	res := GroundedFindingCheckResult{Hint: hint}
	if hint.StartLine <= 0 || hint.EndLine < hint.StartLine || ledger == nil {
		return res
	}

	hintKey := pythondocuments.CanonicalKeyOf(hint.Target)
	var staleMatch *NativeSourceRangeFact

	for _, rng := range ledger.ModelSourceCitations() {
		if pythondocuments.CanonicalKeyOf(rng.Target) != hintKey {
			continue
		}
		if rng.StartLine > hint.StartLine || rng.EndLine < hint.EndLine {
			continue
		}
		if strings.TrimSpace(rng.HostHandle) == "" {
			continue
		}
		copied := rng
		if rng.Revision.Matches(currentRevision) {
			res.Delivery = &copied
			res.Grounded = true
			res.NeedsRevalidation = false
			return res
		}
		staleMatch = &copied
	}

	if staleMatch != nil {
		res.Delivery = staleMatch
		res.Grounded = false
		res.NeedsRevalidation = true
	}
	return res
}
