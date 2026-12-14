package rejectinventory

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/policycode"
)

func sampleInventory() Inventory {
	return Inventory{
		Sites: []Site{
			{
				Rel:       "internal/example/handler.go",
				line:      42,
				Func:      "github.com/lycaon/lycaon/internal/example.Handler",
				Target:    "github.com/lycaon/lycaon/internal/toolrejection.ToolReject",
				Codes:     []string{"EXAMPLE_DENIED"},
				Authority: true,
				Decisions: []DecisionContext{
					{
						Rel:    "internal/example/handler.go",
						Line:   40,
						Inputs: []Input{{Expr: "Admit()", Producer: "github.com/lycaon/lycaon/internal/example.Admit", Resolved: true}},
					},
				},
			},
		},
	}
}

func TestUnwitnessedDecisionsAdmitsTypedHumanDeclinesOnly(t *testing.T) {
	t.Parallel()

	inv := sampleInventory()
	covered := Witness{
		State:    "restricted",
		Code:     "EXAMPLE_DENIED",
		Decision: "github.com/lycaon/lycaon/internal/example.Admit",
	}

	declines := []struct {
		name    string
		witness Witness
	}{
		{
			name: "approval_denied",
			witness: Witness{
				State: "admitted",
				Code:  approvaloutcome.CodeApprovalDenied,
			},
		},
		{
			name: "approval_expired",
			witness: Witness{
				State: "admitted",
				Code:  approvaloutcome.CodeApprovalExpired,
			},
		},
		{
			name: "approval_canceled",
			witness: Witness{
				State: "admitted",
				Code:  approvaloutcome.CodeApprovalCanceled,
			},
		},
		{
			name: "human_decision_disposition",
			witness: Witness{
				State:       "admitted",
				Code:        policycode.SandboxDirectIpDenied.String(),
				Disposition: string(isolation.DispositionHumanDecision),
			},
		},
	}

	for _, tc := range declines {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			findings := UnwitnessedDecisions(inv, []Witness{covered, tc.witness})
			if len(findings) != 0 {
				t.Fatalf("typed human decline %s produced findings: %v", tc.name, findings)
			}
		})
	}
}

func TestUnwitnessedDecisionsReportsUnidentifiedUnknownObservation(t *testing.T) {
	t.Parallel()

	inv := sampleInventory()
	covered := Witness{
		State:    "restricted",
		Code:     "EXAMPLE_DENIED",
		Decision: "github.com/lycaon/lycaon/internal/example.Admit",
	}

	cases := []struct {
		name    string
		witness Witness
	}{
		{
			name: "unknown_code_empty_identity",
			witness: Witness{
				State: "mystery-state",
				Code:  "UNKNOWN_REFUSAL_CODE",
			},
		},
		{
			name: "unknown_code_retry_disposition",
			witness: Witness{
				State:       "retry-state",
				Code:        "UNKNOWN_REFUSAL_CODE",
				Disposition: string(isolation.DispositionRetry),
			},
		},
		{
			name: "known_code_human_disposition_without_identity",
			witness: Witness{
				State:       "missing-identity",
				Code:        "EXAMPLE_DENIED",
				Disposition: string(isolation.DispositionHumanDecision),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			findings := UnwitnessedDecisions(inv, []Witness{covered, tc.witness})
			if len(findings) != 1 {
				t.Fatalf("expected 1 finding for %s, got %d: %v", tc.name, len(findings), findings)
			}
			if !strings.Contains(findings[0].String(), tc.witness.Code) {
				t.Fatalf("finding %q does not name %q", findings[0].String(), tc.witness.Code)
			}
		})
	}
}
