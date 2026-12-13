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
	extTable := toolreach.NewProgramTable(
		map[string]bool{"external": true},
		map[string]map[string]bool{"external": {"dispatch": true}},
	)
	reqOffered := toolreach.Offered([]string{"command", "read"}).
		WithProgramTable(extTable).
		WithBundledPythonAvailable(true)
	sOffered := ReachableSurfaceFromRequest(reqOffered, false, "external -- python3 -m pytest")
	if !sOffered.BundledPythonStageOffered || !sOffered.CommandOffered || !sOffered.NativeReadOffered || !sOffered.ExternalPythonAllowed || !sOffered.PathPythonAllowed || !sOffered.ProjectRunnerAvailable {
		t.Fatalf("unexpected offered surface: %+v", sOffered)
	}

	// Missing bundled service: command offered, but BundledPythonStageOffered MUST be false.
	reqNoBundled := toolreach.Offered([]string{"command", "read"}).WithProgramTable(extTable)
	sNoBundled := ReachableSurfaceFromRequest(reqNoBundled, false, "external -- python3 -m pytest")
	if sNoBundled.BundledPythonStageOffered || !sNoBundled.CommandOffered || !sNoBundled.ExternalPythonAllowed || !sNoBundled.PathPythonAllowed {
		t.Fatalf("absent bundled service must not offer bundled stage: %+v", sNoBundled)
	}

	// External denied (no external dispatch in ProgramTable): suppresses external/path and project runner.
	reqNoExt := toolreach.Offered([]string{"command", "read"}).WithBundledPythonAvailable(true)
	sNoExt := ReachableSurfaceFromRequest(reqNoExt, false, "external -- python3 -m pytest")
	if !sNoExt.BundledPythonStageOffered || sNoExt.ExternalPythonAllowed || sNoExt.PathPythonAllowed || sNoExt.ProjectRunnerAvailable {
		t.Fatalf("external-denied surface must suppress external/path alternatives: %+v", sNoExt)
	}

	reqLoadable := toolreach.Freeze(
		[]string{"request_tools"},
		toolsurface.Compile([]string{"request_tools"}, []string{"command"}),
	).WithBundledPythonAvailable(true)
	sLoadable := ReachableSurfaceFromRequest(reqLoadable, false, "")
	if sLoadable.BundledPythonStageOffered || !sLoadable.RequestToolsAvailable || !slices.Equal(sLoadable.RequestableTools, []string{"command"}) {
		t.Fatalf("unexpected loadable surface: %+v", sLoadable)
	}

	// Read-only posture suppresses external/path and project runner even when command + external are offered.
	sReadOnly := ReachableSurfaceFromRequest(reqOffered, true, "external -- python3 -m pytest")
	if !sReadOnly.ReadOnly || sReadOnly.ExternalPythonAllowed || sReadOnly.PathPythonAllowed || sReadOnly.ProjectRunnerAvailable || sReadOnly.ProjectRunnerCommand != "" {
		t.Fatalf("read-only surface must suppress external/path and project runner: %+v", sReadOnly)
	}
}

func TestOARRecoveryFactsEligibilityAndHeldProtections(t *testing.T) {
	unavailCtx := RecoveryStopContext{
		PolicyCode:            StopPlatformUnavailable,
		InitiatingTool:        "command",
		BundledUnavailable:    true,
		StoppedOperationID:    "op-cmd-1",
		StoppedOperation:      "python3",
		PriorCompletedEffects: 2,
	}

	// 1. Missing bundled service with external allowed -> path and external alternatives allowed.
	f1 := BuildOARRecoveryFacts(ReachableSurface{
		CommandOffered:        true,
		ExternalPythonAllowed: true,
		PathPythonAllowed:     true,
	}, unavailCtx)
	if !f1.BundledUnavailable || !f1.PathAlternativeAllowed || !f1.ExternalAlternativeAllowed || f1.PriorEffects != 2 {
		t.Fatalf("expected path+external alternatives allowed, got %+v", f1)
	}

	// 2. Missing bundled service with external denied -> no alternatives allowed, prior effects preserved.
	f2 := BuildOARRecoveryFacts(ReachableSurface{
		CommandOffered:        true,
		ExternalPythonAllowed: false,
		PathPythonAllowed:     false,
	}, unavailCtx)
	if !f2.BundledUnavailable || f2.PathAlternativeAllowed || f2.ExternalAlternativeAllowed || f2.PriorEffects != 2 {
		t.Fatalf("expected no alternatives when external denied, got %+v", f2)
	}

	// 3. Held operation suppresses alternatives and preserves held identity.
	heldCtx := unavailCtx
	heldCtx.HeldOperationID = "op-held-1"
	f3 := BuildOARRecoveryFacts(ReachableSurface{
		CommandOffered:        true,
		ExternalPythonAllowed: true,
		PathPythonAllowed:     true,
	}, heldCtx)
	if f3.PendingHeldOperationID != "op-held-1" || f3.PathAlternativeAllowed || f3.ExternalAlternativeAllowed {
		t.Fatalf("held operation must suppress alternatives: %+v", f3)
	}

	// 4. Read-only effect denial sets ReadOnlyFormOnly only when no held op is pending.
	f4 := BuildOARRecoveryFacts(ReachableSurface{
		CommandOffered: true,
		ReadOnly:       true,
	}, RecoveryStopContext{
		PolicyCode:            pythonruntime.StopEffectNotAllowed,
		InitiatingTool:        "command",
		StoppedOperationID:    "op-write-1",
		PriorCompletedEffects: 1,
		Target:                "src/app.py",
	})
	if !f4.ReadOnlyFormOnly || f4.PathAlternativeAllowed || f4.ExternalAlternativeAllowed {
		t.Fatalf("read-only effect denial should set ReadOnlyFormOnly: %+v", f4)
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
