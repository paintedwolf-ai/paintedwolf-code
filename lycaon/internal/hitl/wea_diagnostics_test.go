package hitl

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/debugpaths"
	"github.com/lycaon/lycaon/internal/debugretention/debugretentiontest"
	"github.com/lycaon/lycaon/internal/observability/cmddiag"
)

func TestObserveApprovalResolutionWEAParityAndRevalidation(t *testing.T) {
	const sess = "11111111-2222-3333-4444-555555555555"
	planRefused := &ApprovalPlan{ID: "cp-1", ActionDigest: "sha256:action-1"}
	planApproved := &ApprovalPlan{ID: "cp-2", ActionDigest: "sha256:action-1"}
	planOnlyOption := ApprovalOption{
		ID:   "allow_once",
		Kind: ApprovalOptionCurrentAction,
	}
	approved := &DecisionResult{Approved: true, OptionID: "allow_once"}
	refused := &DecisionResult{Approved: false, OptionID: "deny"}

	// Disabled: 0 allocs/op.
	capture := debugretentiontest.NewCapture[cmddiag.Finding](t, debugpaths.KindCommandDiagnostics, cmddiag.Close)
	if observeApprovalResolutionWEA(sess, "cp-1", planRefused, planOnlyOption, approved) {
		t.Fatal("expected false when diagnostics disabled")
	}
	allocs := testing.AllocsPerRun(100, func() {
		_ = observeApprovalResolutionWEA(sess, "cp-1", planRefused, planOnlyOption, approved)
	})
	if allocs != 0 {
		t.Fatalf("disabled observeApprovalResolutionWEA allocated %v allocs/op, want 0", allocs)
	}

	// Enabled: emit one refused plan and one approved plan without alternative grants,
	// then feed plan-only executions through cmddiag.ObserveWEA to verify both
	// digest binding (P1875k2.1) and approved-vs-refused discrimination (P1875k2.6).
	capture.Enable()

	if !observeApprovalResolutionWEA(sess, "cp-1", planRefused, planOnlyOption, refused) {
		t.Fatal("expected refusal observation to enqueue")
	}
	if !observeApprovalResolutionWEA(sess, "cp-2", planApproved, planOnlyOption, approved) {
		t.Fatal("expected superseding approval observation to enqueue")
	}

	observeEffect := func(effectID, planID, digest string) {
		t.Helper()
		ok := cmddiag.ObserveWEA(cmddiag.WEAObservation{
			SessionID: sess,
			ScopeKey:  effectID,
			Settled:   true,
			AuthorityEffects: []cmddiag.WEAAuthorityEffectFact{{
				EffectID:          effectID,
				SessionID:         sess,
				ActionKind:        string(ApprovalOptionCurrentAction),
				TargetRef:         "workspace/repo",
				ActionDigest:      digest,
				ApprovalPlanID:    planID,
				EventSeq:          cmddiag.NextWEASeq(),
				RequiresAuthority: true,
				Executed:          true,
				Settled:           true,
				SourceRef:         "effects/" + effectID,
			}},
		})
		if !ok {
			t.Fatalf("expected effect %s observation to enqueue", effectID)
		}
	}

	observeEffect("eff-approved-match", "cp-2", "sha256:action-1")
	observeEffect("eff-approved-wrong-digest", "cp-2", "sha256:other-digest")
	observeEffect("eff-refused-match", "cp-1", "sha256:action-1")

	findings := capture.Read()
	byScope := make(map[string]cmddiag.Finding, len(findings))
	for _, f := range findings {
		if f.RuleID == cmddiag.RuleWEAUnauthorizedEffect {
			byScope[f.ProgramID] = f
		}
	}

	if f, found := byScope["eff-approved-match"]; found {
		t.Fatalf("matching approved plan must emit 0 unauthorized-effect findings, got %+v", f)
	}
	if f, found := byScope["eff-approved-wrong-digest"]; !found || f.Disposition != cmddiag.DispositionContradiction || !slices.Contains(f.ExecutionIDs, "eff-approved-wrong-digest") {
		t.Fatalf("digest mismatch must emit contradiction, got %+v (all=%+v)", f, findings)
	}
	if f, found := byScope["eff-refused-match"]; !found || f.Disposition != cmddiag.DispositionContradiction || !slices.Contains(f.ExecutionIDs, "eff-refused-match") {
		t.Fatalf("execution against refused plan must emit contradiction, got %+v (all=%+v)", f, findings)
	}
}
