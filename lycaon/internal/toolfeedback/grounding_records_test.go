package toolfeedback

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// Grounding repair names a record query when the request can run it, recall when
// it has only that, and otherwise neither.
func TestGroundingRejectionsReadRecordsOnlyWhenReadable(t *testing.T) {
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
		for name, reach := range map[string]*toolreach.Request{
			"readable":   new(promptstest.RecordsReach(t, recordrelations.Reach{}, "command", "recall")),
			"recall":     new(promptstest.RecordsReach(t, recordrelations.Reach{DeniedKinds: recordrelations.AllKinds()}, "command", "recall")),
			"withheld":   new(promptstest.RecordsReach(t, recordrelations.Reach{DeniedKinds: recordrelations.AllKinds()}, "command")),
			"no command": new(promptstest.StockToolReach(t, "read")),
			"no request": nil,
		} {
			readable, recalls := name == "readable", name == "recall"
			t.Run(tc.code.String()+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				if reach != nil {
					ctx = toolreach.WithRequest(ctx, *reach)
				}
				err := bp.RejectObservation(ctx, tc.tool, "coordinator", nil, &toolrejection.ToolReject{Code: tc.code, Data: tc.data})
				refusal, ok := guidance.RefusalFromError(err)
				if !ok || refusal.Copy == nil {
					t.Fatalf("missing evaluated refusal: %v", err)
				}
				fix := refusal.Copy["fix"]
				if strings.Contains(fix, "sqlite3") != readable {
					t.Fatalf("record query offered = %t, want %t: %q", !readable, readable, fix)
				}
				if strings.Contains(fix, "recall(query=") != recalls {
					t.Fatalf("recall offered = %t, want %t: %q", !recalls, recalls, fix)
				}
				if !readable && !recalls && !strings.Contains(fix, tc.fallback) {
					t.Fatalf("fallback %q missing: %q", tc.fallback, fix)
				}
			})
		}
	}
}
