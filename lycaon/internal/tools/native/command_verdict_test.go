package native

import (
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// Boundary refusals have no execution verdict.
func TestBoundaryRefusalIsUnverifiableNotFailed(t *testing.T) {
	t.Parallel()
	for _, refusal := range []string{"subject", "unattributed"} {
		outcome, reason := command.VerdictFor(&hostcmd.Result{
			ExitCode: 1,
			OK:       false,
			Report:   confine.Report{BoundaryRefusal: refusal},
		})
		if outcome != api.SourceVerdictUnverifiable {
			t.Errorf("refusal %q gave outcome %q, want %q", refusal, outcome, api.SourceVerdictUnverifiable)
		}
		if reason != "boundary_refused" {
			t.Errorf("refusal %q gave reason %q, want %q", refusal, reason, "boundary_refused")
		}
	}
}

func TestOrdinaryExitCodesKeepTheirVerdict(t *testing.T) {
	t.Parallel()
	if outcome, reason := command.VerdictFor(&hostcmd.Result{ExitCode: 0, OK: true}); outcome != api.SourceVerdictPassed || reason != "" {
		t.Errorf("clean exit gave (%q, %q), want (%q, \"\")", outcome, reason, api.SourceVerdictPassed)
	}
	if outcome, reason := command.VerdictFor(&hostcmd.Result{ExitCode: 1, OK: false}); outcome != api.SourceVerdictFailed || reason != "" {
		t.Errorf("failing exit gave (%q, %q), want (%q, \"\")", outcome, reason, api.SourceVerdictFailed)
	}
	// Exit 127 is still an observed process failure.
	if outcome, _ := command.VerdictFor(&hostcmd.Result{ExitCode: 127, OK: false}); outcome != api.SourceVerdictFailed {
		t.Errorf("exit 127 gave %q, want %q", outcome, api.SourceVerdictFailed)
	}
}
