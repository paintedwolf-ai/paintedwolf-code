package review

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workflow/review/reviewdetails"
)

func newReviewFactEvaluationPlane(t *testing.T) (*oar.GuardPipeline, toolfeedback.BlockPlane) {
	t.Helper()
	root := testutil.CheckoutRoot(t)
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallFile(filepath.Join(root, "lycaon/config/packs/painted-wolf/platform/host/anchors/catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	testutil.FailErr(t, "create policy loader", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load policy", err)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load workflow hints", err)
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	plane := toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(hints), nil)}
	return pipeline, plane
}

// TestReviewFactBindingsCatchSameTypeSwapsAndTypeMismatches exercises the real
// submit_verdict refusal -> OAR evaluation path twice with independently varied
// sibling fields of identical types (string, int, []string) so any field swap
// fails against expectations derived directly from the controlled inputs.
func TestReviewFactBindingsCatchSameTypeSwapsAndTypeMismatches(t *testing.T) {
	_, plane := newReviewFactEvaluationPlane(t)

	scenarios := []struct {
		name             string
		reason           string
		expectedCall     hostsyntax.CallShape
		terminalValue    string
		attempt          int
		iterationCap     int
		missingReviewers []string
		uncitedReviewers []string
		ungroundedSample []string
		observedHandles  []string
	}{
		{
			name:             "scenario_alpha",
			reason:           "alpha-reason-unique",
			expectedCall:     describeVerdictCall("{verdict: ALPHA}"),
			terminalValue:    "ALPHA_TERMINAL",
			attempt:          2,
			iterationCap:     5,
			missingReviewers: []string{"rev-alpha-missing"},
			uncitedReviewers: []string{"rev-alpha-uncited"},
			ungroundedSample: []string{"handle#alpha-ungrounded"},
			observedHandles:  []string{"handle#alpha-observed"},
		},
		{
			name:             "scenario_beta",
			reason:           "beta-reason-distinct",
			expectedCall:     describeVerdictCall("{verdict: BETA}"),
			terminalValue:    "BETA_TERMINAL",
			attempt:          7,
			iterationCap:     9,
			missingReviewers: []string{"rev-beta-missing"},
			uncitedReviewers: []string{"rev-beta-uncited"},
			ungroundedSample: []string{"handle#beta-ungrounded"},
			observedHandles:  []string{"handle#beta-observed"},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			details := map[string]any{
				"reason":            sc.reason,
				"expected_call":     sc.expectedCall,
				"terminal_value":    sc.terminalValue,
				"attempt":           sc.attempt,
				"iteration_cap":     sc.iterationCap,
				"missing_reviewers": sc.missingReviewers,
				"uncited_reviewers": sc.uncitedReviewers,
				"ungrounded_sample": sc.ungroundedSample,
				"observed_handles":  sc.observedHandles,
			}
			out := &tools.ToolInvocationOut{}
			_, rawErr := rejectSubmitVerdict(
				tools.ToolContext{Effects: tools.InvocationEffects{Out: out}},
				policycode.SubmitVerdictInvalid,
				"review-phase",
				details,
			)
			reject := toolrejection.AsToolReject(rawErr)
			if reject == nil || !reject.ReviewDetails.Authenticated() {
				t.Fatalf("expected ToolReject with authenticated ReviewDetails, got %v", rawErr)
			}
			if reject.ReviewDetails.SourceSymbol() != oar.ReviewDetailSourceSymbol {
				t.Fatalf("ReviewDetails.SourceSymbol = %q, want %q", reject.ReviewDetails.SourceSymbol(), oar.ReviewDetailSourceSymbol)
			}
			// Independent expectations directly from controlled inputs (no production helper).
			vals := reject.ReviewDetails.CloneValues()
			if vals["paintedwolf.review_reason"] != sc.reason {
				t.Fatalf("paintedwolf.review_reason = %v, want %q", vals["paintedwolf.review_reason"], sc.reason)
			}
			if vals["paintedwolf.review_expected_call"] != sc.expectedCall.String() {
				t.Fatalf("paintedwolf.review_expected_call = %v, want %q", vals["paintedwolf.review_expected_call"], sc.expectedCall)
			}
			if vals["paintedwolf.review_terminal_value"] != sc.terminalValue {
				t.Fatalf("paintedwolf.review_terminal_value = %v, want %q", vals["paintedwolf.review_terminal_value"], sc.terminalValue)
			}
			if vals["paintedwolf.review_attempt"] != sc.attempt {
				t.Fatalf("paintedwolf.review_attempt = %v, want %d", vals["paintedwolf.review_attempt"], sc.attempt)
			}
			if vals["paintedwolf.review_iteration_cap"] != sc.iterationCap {
				t.Fatalf("paintedwolf.review_iteration_cap = %v, want %d", vals["paintedwolf.review_iteration_cap"], sc.iterationCap)
			}
			if got, _ := vals["paintedwolf.review_missing_reviewers"].([]string); !slices.Equal(got, sc.missingReviewers) {
				t.Fatalf("paintedwolf.review_missing_reviewers = %v, want %v", got, sc.missingReviewers)
			}
			if got, _ := vals["paintedwolf.review_uncited_reviewers"].([]string); !slices.Equal(got, sc.uncitedReviewers) {
				t.Fatalf("paintedwolf.review_uncited_reviewers = %v, want %v", got, sc.uncitedReviewers)
			}
			if got, _ := vals["paintedwolf.review_ungrounded_sample"].([]string); !slices.Equal(got, sc.ungroundedSample) {
				t.Fatalf("paintedwolf.review_ungrounded_sample = %v, want %v", got, sc.ungroundedSample)
			}
			if got, _ := vals["paintedwolf.review_observed_handles"].([]string); !slices.Equal(got, sc.observedHandles) {
				t.Fatalf("paintedwolf.review_observed_handles = %v, want %v", got, sc.observedHandles)
			}
			if _, leaked := reject.Data["review_reason"]; leaked {
				t.Fatalf("raw ToolReject.Data must not synthesize review_reason bypass key")
			}

			// Verify end-to-end consumption through the real OAR rule evaluator.
			ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: t.Name()})
			failure := plane.RejectObservation(ctx, "submit_verdict", "coordinator", nil, reject)
			refusal, ok := guidance.RefusalFromError(failure)
			if !ok {
				t.Fatalf("expected OAR refusal, got %v", failure)
			}
			if !strings.Contains(refusal.Copy["cause"], sc.reason) {
				t.Fatalf("rendered OAR cause %q missing independent reason %q", refusal.Copy["cause"], sc.reason)
			}
			if strings.Contains(refusal.Copy["cause"], sc.terminalValue) {
				t.Fatalf("rendered OAR cause %q leaked sibling string field %q", refusal.Copy["cause"], sc.terminalValue)
			}
		})
	}

	t.Run("rejects_mismatched_review_detail_type", func(t *testing.T) {
		_, err := rejectSubmitVerdict(
			tools.ToolContext{},
			policycode.SubmitVerdictInvalid,
			"review-phase",
			map[string]any{"attempt": "not-an-int"},
		)
		if err == nil {
			t.Fatal("rejectSubmitVerdict accepted string attempt, want error")
		}
		if reject := toolrejection.AsToolReject(err); reject != nil {
			t.Fatalf("mismatched detail type must not produce a ToolReject carrier, got %+v (authenticated=%v)", reject, reject.ReviewDetails.Authenticated())
		}

		// Positive control: the same call with an int attempt produces an authenticated ToolReject.
		_, okErr := rejectSubmitVerdict(
			tools.ToolContext{},
			policycode.SubmitVerdictInvalid,
			"review-phase",
			map[string]any{"attempt": 2},
		)
		reject := toolrejection.AsToolReject(okErr)
		if reject == nil || !reject.ReviewDetails.Authenticated() {
			t.Fatalf("valid int attempt must produce authenticated ToolReject, got %v", okErr)
		}
		if got, ok := reject.ReviewDetails.Value("paintedwolf.review_attempt"); !ok || got != 2 {
			t.Fatalf("paintedwolf.review_attempt = (%v, %v), want (2, true)", got, ok)
		}
	})
}

func TestUnauthenticatedReviewDetailsFailClosedEndToEnd(t *testing.T) {
	pipeline, plane := newReviewFactEvaluationPlane(t)

	const forgedReason = "forged-unauthenticated-reason"
	forged := &toolrejection.ToolReject{
		Code:          policycode.SubmitVerdictInvalid,
		Data:          map[string]any{"review_reason": forgedReason},
		ReviewDetails: &reviewdetails.Details{},
	}
	ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: t.Name()})
	failure := plane.RejectObservation(ctx, "submit_verdict", "coordinator", nil, forged)
	if failure == nil {
		t.Fatal("RejectObservation with unauthenticated ReviewDetails returned nil, want fail-closed error")
	}
	if refusal, ok := guidance.RefusalFromError(failure); ok {
		if strings.Contains(refusal.Copy["cause"], forgedReason) {
			t.Fatalf("unauthenticated ReviewDetails leaked forged reason %q into refusal cause %q", forgedReason, refusal.Copy["cause"])
		}
	}

	// Direct pipeline observation confirms TraceErrored without publishing forged review facts.
	gc := oar.NewGuardContext()
	gc.ObserveToolCall("submit_verdict", nil)
	toolfeedback.ApplyToolRejectObservations(gc, forged)
	res, err := pipeline.EvaluateBlock(ctx, oar.AnchorToolRejected, gc)
	testutil.FailErr(t, "EvaluateBlock(forged review details)", err)
	sawErrored := false
	for _, entry := range res.Trace.Entries {
		if entry.Outcome == oar.TraceErrored {
			sawErrored = true
			break
		}
	}
	if !sawErrored {
		t.Fatalf("expected TraceErrored on unauthenticated ReviewDetails, got trace=%+v", res.Trace.Entries)
	}
}
