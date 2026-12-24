package toolfeedback

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Grounding repair names recall only when the request offered it; producer
// data claiming otherwise cannot change that.
func TestGroundingRejectionsNameRecallOnlyWhenOffered(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tc := range []struct {
		code     policycode.Code
		tool     string
		fallback string
		data     map[string]any
	}{
		{policycode.SubmitVerdictCitationUngrounded, "submit_verdict", "Cite only handles shown", map[string]any{"review_ungrounded_sample": []string{"read#9"}}},
		{policycode.SubmitVerdictCitationsRequired, "submit_verdict", "Cite only handles shown", nil},
		{policycode.FindingUngrounded, "record_finding", "acquire missing evidence through an available tool", map[string]any{"offenders_sample": "grep#9"}},
	} {
		for _, offered := range [][]string{{"read", "recall"}, {"read"}, nil} {
			callable := len(offered) == 2
			t.Run(tc.code.String()+"/"+strings.Join(offered, ","), func(t *testing.T) {
				ctx := t.Context()
				if offered != nil {
					ctx = toolreach.WithRequest(ctx, toolreach.Offered(offered))
				}
				data := map[string]any{"can_recall": !callable}
				for k, v := range tc.data {
					data[k] = v
				}
				err := bp.RejectObservation(ctx, tc.tool, "coordinator", nil, &toolrejection.ToolReject{Code: tc.code, Data: data})
				refusal, ok := guidance.RefusalFromError(err)
				if !ok || refusal.Copy == nil {
					t.Fatalf("missing evaluated refusal: %v", err)
				}
				fix := refusal.Copy["fix"]
				if callable && !strings.Contains(fix, `recall(query="`) {
					t.Fatalf("offered recall missing from repair: %q", fix)
				}
				if !callable && strings.Contains(fix, "recall") {
					t.Fatalf("repair names recall without offering it: %q", fix)
				}
				if !callable && !strings.Contains(fix, tc.fallback) {
					t.Fatalf("fallback %q missing: %q", tc.fallback, fix)
				}
			})
		}
	}
}
