package toolrejection_test

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type codedRejectionErr struct {
	code policycode.Code
	msg  string
}

func (e codedRejectionErr) Error() string                  { return e.msg }
func (e codedRejectionErr) RejectionCode() policycode.Code { return e.code }

func TestCitationsRequiredCodesProjectSingleObservationToken(t *testing.T) {
	for _, code := range []policycode.Code{
		policycode.InvestCitationsRequired,
		policycode.SynthCitationsRequired,
	} {
		got := (&toolrejection.ToolReject{Code: code}).ObservationToken()
		if got != toolrejection.RejectObservationCitationsRequired {
			t.Fatalf("ObservationToken(%q) = %q, want %q", code, got, toolrejection.RejectObservationCitationsRequired)
		}
	}
}

func TestAsToolRejectPreservesCodedRejection(t *testing.T) {
	wrapped := fmt.Errorf("advance: %w", codedRejectionErr{
		code: policycode.WorkflowVersionUnavailable,
		msg:  "workflow plan@1.0.0 is unavailable and cannot be resumed",
	})
	got := toolrejection.AsToolReject(wrapped)
	if got == nil || got.Code != policycode.WorkflowVersionUnavailable {
		t.Fatalf("AsToolReject(wrapped) = %+v, want %q", got, policycode.WorkflowVersionUnavailable)
	}
	if reason, _ := got.Data["reason"].(string); reason != wrapped.Error() {
		t.Fatalf("AsToolReject(wrapped) reason = %q, want %q", reason, wrapped.Error())
	}
	if zero := toolrejection.AsToolReject(codedRejectionErr{msg: "plain error"}); zero != nil {
		t.Fatalf("AsToolReject(zero code) = %+v, want nil", zero)
	}
}
