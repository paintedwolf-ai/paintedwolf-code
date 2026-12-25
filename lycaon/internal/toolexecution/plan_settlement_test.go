package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// No call runs before an open move of its project's plan is carried out,
// whether the call is a tool of its own or enters a command program.
func TestAToolRunsOnlyAfterItsProjectsPlansAreSettled(t *testing.T) {
	for _, entry := range []bool{false, true} {
		t.Run(fmt.Sprintf("program entry=%t", entry), func(t *testing.T) {
			registry := tools.NewDefaultRegistry()
			var steps []string
			testutil.FailErr(t, "register command", registry.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				steps = append(steps, "run")
				return "ran", nil
			}))
			executor := NewExecutor(nil, registry, "implement")
			if entry {
				executor.SetProgramEntry("command", nil)
			}
			unsettled := errors.New("the plan is in the wrong place")
			failure := unsettled
			executor.Boundary.SetPlanSettlement(func(_ context.Context, projectID string) error {
				steps = append(steps, "settle "+projectID)
				return failure
			})
			tctx := fixtureToolContext(t.TempDir())
			tctx.Identity.ProjectID = "project"

			if _, err := executor.Invoke(t.Context(), "command", map[string]any{"command": "pwd"}, tctx); !errors.Is(err, unsettled) {
				t.Fatalf("call with an unsettled plan = %v, want %v", err, unsettled)
			}
			failure = nil
			_, err := executor.Invoke(t.Context(), "command", map[string]any{"command": "pwd"}, tctx)
			testutil.FailErr(t, "call with a settled plan", err)
			if len(steps) != 3 || steps[0] != "settle project" || steps[1] != "settle project" || steps[2] != "run" {
				t.Fatalf("steps = %v", steps)
			}
		})
	}
}
