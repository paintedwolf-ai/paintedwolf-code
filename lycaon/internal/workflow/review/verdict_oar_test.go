package review

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkflowVerdictRefusalsRetainPolicyOccurrenceAndStructuredCause(t *testing.T) {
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
	for _, code := range []string{
		policycode.SubmitVerdictInvalid.String(), policycode.SubmitVerdictUnavailable.String(), policycode.SubmitVerdictIterationCap.String(),
		policycode.SubmitVerdictReviewerMissing.String(), policycode.SubmitVerdictCitationsRequired.String(),
		policycode.SubmitVerdictCitationUngrounded.String(), policycode.SubmitVerdictReviewerUncited.String(),
	} {
		t.Run(code, func(t *testing.T) {
			rule, ok := rules.Get(code)
			if !ok {
				t.Fatalf("missing rule %s", code)
			}
			rule.OnFire = []oar.OnFireAction{oar.OnFireIncrementCounter}
			ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: t.Name()})
			out := &tools.ToolInvocationOut{}
			details := map[string]any{
				"reason": "invalid {{ literal }} field", "expected_call": "submit_verdict(current schema)",
				"attempt": 4, "iteration_cap": 4, "terminal_value": "DECIDED",
				"missing_reviewers": []string{"reviewer-1"}, "uncited_reviewers": []string{"reviewer-2"},
				"ungrounded_sample": []string{"missing#3"}, "observed_handles": []string{"observed#4"},
			}
			body, original := rejectSubmitVerdict(tools.ToolContext{Effects: tools.InvocationEffects{Out: out}}, policycodetest.Resolve(t, code), "review-phase", details)
			reject := toolrejection.AsToolReject(original)
			if body != "" || reject == nil || reject.Code.String() != code {
				t.Fatalf("verdict refusal: output=%q error=%v want %s", body, original, code)
			}
			failure := plane.RejectObservation(ctx, "submit_verdict", "coordinator", nil, reject)
			refusal, ok := guidance.RefusalFromError(failure)
			got := toolrejection.AsToolReject(failure)
			if !ok || refusal.Code().String() != code || !errors.Is(failure, reject) || got == nil || got.Code != reject.Code || !reflect.DeepEqual(got.Data, reject.Data) || !carriesRuleCopy(refusal.Copy) {
				t.Fatalf("lost evaluated refusal or original cause: %v", failure)
			}
			if count := pipeline.Counters().Get(t.Name(), rule.Qualified(), oar.CounterFire); count != 1 {
				t.Fatalf("refusal fired %d times", count)
			}
			if code == policycode.SubmitVerdictInvalid.String() && !strings.Contains(refusal.Copy["cause"], "invalid {{ literal }} field") {
				t.Fatalf("host observation was lost or reinterpreted: %+v", refusal.Copy)
			}
			feedback := out.Facts.FeedbackFor(policycodetest.Resolve(t, code))
			if out.Facts.Resolution() != api.ToolResultOutcomeRejected || feedback.Subject == nil || feedback.Subject.ID != "review-phase" {
				t.Fatalf("lost phase feedback identity: %+v", out.Facts)
			}
			if feedback.Details["expected_call"] != details["expected_call"] {
				t.Fatalf("lost current schema: %+v", feedback.Details)
			}
		})
	}
}

// carriesRuleCopy reports whether a decision kept the rule's evaluated copy:
// every shipped rule says what happened and why.
func carriesRuleCopy(copy map[string]string) bool {
	for _, member := range []string{"what", "cause"} {
		if copy[member] == "" {
			return false
		}
	}
	return true
}
