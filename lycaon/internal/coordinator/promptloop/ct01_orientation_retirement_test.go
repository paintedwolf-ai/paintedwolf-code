package promptloop

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

// A1: Retired orientation tools return literal TOOL_NOT_OFFERED and tailor
// recovery copy to the receiving request's actual reach for command,
// independently of live native program dispositions.
func TestRetiredOrientationToolsRecoverByRequestReach(t *testing.T) {
	for _, retiredTool := range []string{"summarize", "survey_repo"} {
		if toolcontract.CommandFormTool(retiredTool) {
			t.Fatalf("%s must not remain a live command-form tool", retiredTool)
		}
		if _, ok := toolcontract.RetiredCommandForms(retiredTool); ok {
			t.Fatalf("%s must not remain in live native program dispositions", retiredTool)
		}
		if !toolcontract.RetiredToCommand(retiredTool) {
			t.Fatalf("%s must remain retired with command as public successor", retiredTool)
		}
	}

	reg := tools.NewDefaultRegistry()
	active := tools.NewMemoryActivation()
	loop := discoveryRecoveryLoop(t, reg, active.Active)

	cases := []struct {
		name               string
		offered            []string
		deferred           []string
		surfaceID          string
		wantRetiredCommand bool
		wantFixContains    []string
		wantFixExcludes    []string
	}{
		{
			name:               "callable-successor",
			offered:            []string{"command", "recall"},
			surfaceID:          "implement",
			wantRetiredCommand: true,
			wantFixContains:    []string{"command("},
			wantFixExcludes:    []string{"request_tools("},
		},
		{
			name:               "loadable-successor",
			offered:            []string{"recall", "request_tools"},
			deferred:           []string{"command"},
			surfaceID:          "implement",
			wantRetiredCommand: true,
			wantFixContains:    []string{`request_tools(need="command")`, "command("},
		},
		{
			name:               "unavailable-successor-rootless",
			offered:            []string{"recall", "web_search"},
			surfaceID:          "no_folder_allowlist",
			wantRetiredCommand: false,
			wantFixContains:    []string{"Choose an available tool"},
			wantFixExcludes:    []string{"command(", "request_tools("},
		},
		{
			name:               "unavailable-successor-restricted-worker",
			offered:            []string{"recall"},
			deferred:           []string{"command"},
			surfaceID:          "worker_readonly",
			wantRetiredCommand: false,
			wantFixContains:    []string{"Choose an available tool"},
			wantFixExcludes:    []string{"command(", "request_tools("},
		},
	}

	for _, retiredTool := range []string{"summarize", "survey_repo"} {
		for _, tc := range cases {
			t.Run(retiredTool+"/"+tc.name, func(t *testing.T) {
				tctx := tools.ToolContext{
					Identity: tools.InvocationIdentity{SessionID: "s1", Agent: "coordinator"},
					Turn: tools.InvocationTurn{
						TurnSurfaceID:        tc.surfaceID,
						TurnOfferedToolNames: tc.offered,
						TurnToolPlan:         toolsurface.Compile(tc.offered, tc.deferred),
					},
				}
				reject := loop.Tools.rejectToolOccurrence(t.Context(), &api.Session{ID: "s1"}, api.ToolCall{
					Name: retiredTool,
					Args: map[string]any{"path": "."},
				}, tctx, "TOOL_NOT_OFFERED", nil)
				if reject == nil {
					t.Fatal("expected refusal")
				}
				if reject.Code() != "TOOL_NOT_OFFERED" {
					t.Fatalf("code = %q, want TOOL_NOT_OFFERED", reject.Code())
				}
				tr := toolrejection.AsToolReject(reject)
				if tr == nil {
					t.Fatal("expected ToolReject cause")
				}
				gotRetired, _ := tr.Data["tool_retired_to_command"].(bool)
				if gotRetired != tc.wantRetiredCommand {
					t.Fatalf("tool_retired_to_command = %v, want %v (data=%+v)", gotRetired, tc.wantRetiredCommand, tr.Data)
				}
				if tr.Data["tool_loadable"] != false {
					t.Fatalf("retired tool must never be loadable: %+v", tr.Data)
				}
				fix := reject.Copy["fix"]
				for _, want := range tc.wantFixContains {
					if !strings.Contains(fix, want) {
						t.Errorf("fix %q missing %q", fix, want)
					}
				}
				for _, forbid := range tc.wantFixExcludes {
					if strings.Contains(fix, forbid) {
						t.Errorf("fix %q unexpectedly contains %q", fix, forbid)
					}
				}
				if offered, _ := tr.Data["offered_tools"].([]string); slices.Contains(offered, retiredTool) {
					t.Fatalf("retired tool %s appeared in offered_tools: %v", retiredTool, offered)
				}
			})
		}
	}
}
