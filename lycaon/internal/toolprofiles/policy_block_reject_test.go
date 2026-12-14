package toolprofiles_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPolicyBlockRejectPreservesProducerCode(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		decision *platform.PolicyDecision
		wantCode policycode.Code
		wantData map[string]any
	}{
		{
			name: "profile_denied_default_data",
			decision: &platform.PolicyDecision{
				Blocked:    true,
				RejectCode: policycode.ToolProfileDenied,
			},
			wantCode: policycode.ToolProfileDenied,
			wantData: map[string]any{"tool": "write", "profile": "explore_readonly"},
		},
		{
			name: "approval_rule_denied_preserves_data",
			decision: &platform.PolicyDecision{
				Blocked:    true,
				RejectCode: policycode.ApprovalRuleDenied,
				RejectData: map[string]any{"tool": "write", "profile": "implement", "path": "/etc/hosts"},
			},
			wantCode: policycode.ApprovalRuleDenied,
			wantData: map[string]any{"tool": "write", "profile": "implement", "path": "/etc/hosts"},
		},
		{
			name: "runtime_exclusion_code",
			decision: &platform.PolicyDecision{
				Blocked:    true,
				RejectCode: policycode.WebSearchDisabled,
			},
			wantCode: policycode.WebSearchDisabled,
			wantData: map[string]any{"tool": "web_search", "profile": "implement"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tool, _ := tc.wantData["tool"].(string)
			profile, _ := tc.wantData["profile"].(string)
			reject, err := toolprofiles.PolicyBlockReject(tc.decision, tool, profile)
			testutil.FailErr(t, "PolicyBlockReject", err)
			if reject == nil {
				t.Fatal("PolicyBlockReject returned nil reject")
			}
			if reject.Code != tc.wantCode {
				t.Fatalf("reject.Code = %q, want %q", reject.Code, tc.wantCode)
			}
			if reject.FailureClass != api.FailureClassPolicyRejection {
				t.Fatalf("reject.FailureClass = %q, want %q", reject.FailureClass, api.FailureClassPolicyRejection)
			}
			for k, wantV := range tc.wantData {
				if reject.Data[k] != wantV {
					t.Fatalf("reject.Data[%q] = %v, want %v", k, reject.Data[k], wantV)
				}
			}
		})
	}
}

func TestPolicyBlockRejectRejectsMissingCodeWithTypedError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		decision *platform.PolicyDecision
	}{
		{name: "nil_decision", decision: nil},
		{name: "blocked_without_code", decision: &platform.PolicyDecision{Blocked: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reject, err := toolprofiles.PolicyBlockReject(tc.decision, "write", "implement")
			if reject != nil {
				t.Fatalf("reject = %+v, want nil", reject)
			}
			var invalidErr *toolprofiles.InvalidPolicyDecisionError
			if !errors.As(err, &invalidErr) {
				t.Fatalf("err = %T (%v), want *toolprofiles.InvalidPolicyDecisionError", err, err)
			}
			if invalidErr.Tool != "write" || invalidErr.ProfileID != "implement" {
				t.Fatalf("InvalidPolicyDecisionError = %+v, want tool=write profile=implement", invalidErr)
			}
			if strings.Contains(err.Error(), policycode.ToolProfileDenied.String()) {
				t.Fatalf("error %q falsely attributed %s", err.Error(), policycode.ToolProfileDenied)
			}
		})
	}
}
