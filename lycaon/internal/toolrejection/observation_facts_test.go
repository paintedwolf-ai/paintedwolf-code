package toolrejection_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestCitationsRequiredCodesProjectSingleObservationToken(t *testing.T) {
	for _, code := range []policycode.Code{
		policycode.InvestCitationsRequired,
		policycode.SynthCitationsRequired,
	} {
		got := (&toolrejection.ToolReject{Code: code.String()}).ObservationToken()
		if got != toolrejection.RejectObservationCitationsRequired {
			t.Fatalf("ObservationToken(%q) = %q, want %q", code, got, toolrejection.RejectObservationCitationsRequired)
		}
	}
}
