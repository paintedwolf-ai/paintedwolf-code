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

	declines := map[string]Witness{
		"human_decision_disposition": {
			State:       "admitted",
			Code:        policycode.SandboxDirectIpDenied.String(),
			Disposition: string(isolation.DispositionHumanDecision),
		},
	}
	for _, code := range approvaloutcome.RequiredCodes() {
		declines[code] = Witness{State: "admitted", Code: code}
	}
	for name, decline := range declines {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			findings := UnwitnessedDecisions(inv, []Witness{covered, decline})
			if len(findings) != 0 {
				t.Fatalf("typed human decline %s produced findings: %v", name, findings)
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
