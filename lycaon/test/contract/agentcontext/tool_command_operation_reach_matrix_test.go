//go:build !race

package contract

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

// TOOL_COMMAND_OPERATION recovers through command only where command can run
// the operation: directly when callable, after loading when loadable, and
// never when command is out of reach or the operation's forms are forbidden.
func TestToolCommandOperationRecoveryFollowsCommandReach(t *testing.T) {
	t.Cleanup(hoststate.HoldAuthorityMemos())
	rs, _, _, bp := effectiveOARBlockPlane(t)
	states, err := hoststate.CoordinatorStates(t.Context())
	contractcheck.FailErr(t, "CoordinatorStates", err)

	var callableMutating, deferredNoLoader *hoststate.TurnAuthority
	var forbiddenReadOnly []*hoststate.TurnAuthority
	seenReadOnlyReach := map[string]bool{}
	for _, st := range states {
		if st.Excluded {
			continue
		}
		auth, freezeErr := hoststate.FreezeTurnAuthority(t.Context(), st)
		contractcheck.FailErr(t, "FreezeTurnAuthority "+st.ID, freezeErr)
		status := auth.Reach.Status(toolreach.ProgramTool)
		switch {
		case callableMutating == nil && status == toolreach.Callable && auth.Reach.ProgramMode("patch", "mutation"):
			copied := auth
			callableMutating = &copied
		case deferredNoLoader == nil && status == toolreach.Absent && auth.Reach.Status(toolreach.LoaderTool) == toolreach.Absent:
			copied := auth
			deferredNoLoader = &copied
		case status == toolreach.Callable && !auth.Reach.ProgramMode("patch", "mutation") && auth.Reach.Program("cat"):
			// renderCommandOpRefusal only inspects auth.Reach (command/loader reach and admitted programs).
			rk := fmt.Sprintf("%d|%d|%s|%s",
				status, auth.Reach.Status(toolreach.LoaderTool),
				strings.Join(auth.Offered, ","), strings.Join(auth.Plan.DeferredNames(), ","))
			if !seenReadOnlyReach[rk] {
				seenReadOnlyReach[rk] = true
				copied := auth
				forbiddenReadOnly = append(forbiddenReadOnly, &copied)
			}
		}
	}
	if callableMutating == nil || deferredNoLoader == nil || len(forbiddenReadOnly) == 0 {
		t.Fatalf("missing coordinator reach states: callable=%v noLoader=%v readOnly=%d",
			callableMutating != nil, deferredNoLoader != nil, len(forbiddenReadOnly))
	}

	t.Run("command_callable_with_admitted_form", func(t *testing.T) {
		got := nextCallTools(renderCommandOpRefusal(t, bp, &callableMutating.Reach, "write"))
		if !slices.Contains(got, "command") || slices.Contains(got, toolreach.LoaderTool) {
			t.Errorf("callable command next calls = %v, want command without loading", got)
		}
	})

	t.Run("command_loadable", func(t *testing.T) {
		plan := toolsurface.Compile([]string{toolreach.LoaderTool}, []string{toolreach.ProgramTool})
		for need, programs := range map[string]toolreach.Programs{
			"read":  forbiddenReadOnly[0].ProgramReach,
			"write": callableMutating.ProgramReach,
		} {
			reach := toolreach.Freeze([]string{toolreach.LoaderTool}, plan).WithPrograms(programs)
			got := nextCallTools(renderCommandOpRefusal(t, bp, &reach, need))
			if !slices.Contains(got, toolreach.LoaderTool) || !slices.Contains(got, "command") {
				t.Errorf("loadable command %s next calls = %v, want loading then command", need, got)
			}
		}
	})

	t.Run("command_out_of_reach", func(t *testing.T) {
		explicitDeferred := toolreach.Freeze([]string{"ask_user"}, toolsurface.Compile(nil, []string{"command"})).
			WithPrograms(func(string) bool { return true })
		workerStates, wErr := hoststate.WorkerStates(t.Context())
		contractcheck.FailErr(t, "WorkerStates", wErr)
		for _, ws := range workerStates {
			if ws.Excluded || ws.ToolProfile != "explore_readonly" {
				continue
			}
			wAuth, fErr := hoststate.FreezeWorkerAuthority(t.Context(), ws)
			contractcheck.FailErr(t, "FreezeWorkerAuthority", fErr)
			forbiddenReadOnly = append(forbiddenReadOnly, &wAuth)
			break
		}
		cases := map[string]struct {
			reach *toolreach.Request
			need  string
		}{
			"coordinator_no_loader": {&deferredNoLoader.Reach, "read"},
			"deferred_no_loader":    {&explicitDeferred, "read"},
			"unknown_reach":         {nil, "write"},
		}
		for i, auth := range forbiddenReadOnly {
			cases[fmt.Sprintf("read_only_%d", i)] = struct {
				reach *toolreach.Request
				need  string
			}{&auth.Reach, "write"}
		}
		for label, tc := range cases {
			if got := nextCallTools(renderCommandOpRefusal(t, bp, tc.reach, tc.need)); slices.Contains(got, "command") || slices.Contains(got, toolreach.LoaderTool) {
				t.Errorf("%s next calls = %v, want no command or loading", label, got)
			}
		}
	})

	t.Run("partial_multi_form_admission", func(t *testing.T) {
		verifyPartialMultiFormAndStepFallback(t, rs, bp, deferredNoLoader)
	})
}
