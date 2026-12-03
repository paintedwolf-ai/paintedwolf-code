package session

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestHeldTerminalBuildRecovery(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	const code = "SANDBOX_TERMINAL_OPERATION_REFUSED"
	const output = `{"text":"sandbox-exec: sandbox_apply: Operation not permitted","running":true}`
	for _, tc := range []struct {
		name, tool                  string
		external, observed, running bool
	}{
		{"shell still open", "terminal_read", true, true, true},
		{"terminal closed", "terminal_close", true, true, false},
		{"external execution unavailable", "terminal_snapshot", false, true, true},
		{"text alone", "terminal_send", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reach := toolreach.Offered([]string{tc.tool, "command"}).WithProgramTable(toolreach.NewProgramTable(
				map[string]bool{"external": tc.external}, map[string]map[string]bool{"external": {"dispatch": tc.external}},
			))
			ctx := toolreach.WithRequest(t.Context(), reach)
			obs := confine.Observation{Applied: true, Running: tc.running}
			if tc.observed {
				obs.Refusals = confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
					{Operation: "system-fsctl", Process: "swift-package", Recovery: confine.RecoverHostExecution},
				}}
			}
			result, facts := mgr.ToolPolicy.AfterTool(ctx, &api.Session{ID: "native-build"}, tc.tool, map[string]any{"id": "held"}, output, 1, guidance.ToolResultFacts{Confine: obs})
			if facts.HasCode(code) != tc.observed || strings.Contains(result, "only the failed step") != (tc.observed && tc.external) {
				t.Fatalf("unexpected terminal recovery: %s", result)
			}
		})
	}
}
