package phases_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// In every phase of the shipped workflows a refused exit names exactly the exits
// that can be taken then, and one that is not open says what it waits for.
func TestARefusalNamesTheExitsThatCanBeTaken(t *testing.T) {
	mgr, sessions, _, dir := testManagerWithRegistry(t)
	raw, _ := testManagerDBs.Load(mgr)
	database := raw.(db.Handle)
	var opened, refused int
	registry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "load workflows", err)
	for key, manifest := range registry.All() {
		if !registry.CatalogStartable(manifest.ID, manifest.Version) {
			continue
		}
		sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create session", err)
		run, err := startRun(t.Context(), mgr, sess.ID, manifest.ID, manifest.Version)
		if err != nil {
			t.Errorf("start %s: %v", key, err)
			continue
		}
		started, err := mgr.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "read variables", err)
		started = runstate.DeepCloneVars(started)
		delete(started, runstate.HostAutoAdvancedFromKey)
		delete(started, "user_feedback")
		for _, phase := range manifest.PhaseDefs {
			met := runstate.DeepCloneVars(started)
			for _, gate := range phase.Gates {
				met = runstate.SatisfyGateInVars(met, gate)
			}
			for state, vars := range map[string]map[string]any{
				"just begun":      started,
				"gates passed":    met,
				"a question open": withPendingFeedback(met, phase.ID, "Which one?"),
				"approval open":   runstate.SetHostVar(runstate.DeepCloneVars(started), "human_approval.active", true),
			} {
				_, err := database.ExecContext(t.Context(), `UPDATE workflow_runs SET current_phase = ?, status = 'running' WHERE id = ?`, phase.ID, run.ID)
				testutil.FailErr(t, "enter phase", err)
				run, err = mgr.Store.Runs.Get(t.Context(), run.ID)
				testutil.FailErr(t, "read run", err)
				testutil.FailErr(t, "set variables", mgr.Store.State.UpdateVars(t.Context(), run, dir, vars))
				where := key + "/" + phase.ID + ", " + state
				refusal := exitRefusal(t, mgr.Phases, run.ID, phase.ID, "no-such-exit")
				if refusal == nil {
					t.Fatalf("%s: an unknown exit was taken", where)
				}
				open, _ := refusal.Data["open_transitions"].([]string)
				next, _ := refusal.Data["next_phase_open"].(bool)
				ways := map[string]bool{"": next}
				for _, choice := range phase.Transitions {
					ways[choice.ID] = slices.Contains(open, choice.ID)
				}
				for way, told := range ways {
					got := exitRefusal(t, mgr.Phases, run.ID, phase.ID, way)
					if told != (got == nil) {
						t.Errorf("%s: exit %q told open = %t, refused with %+v", where, way, told, got)
					}
					if got == nil {
						opened++
						continue
					}
					refused++
					if blocked, _ := got.Data["blocked"].(string); got.Code == policycode.WorkflowTransitionNotArmed && blocked == "" {
						t.Errorf("%s: exit %q does not say what it waits for: %+v", where, way, got.Data)
					}
				}
			}
		}
	}
	if opened == 0 || refused == 0 {
		t.Fatalf("the phases had %d open and %d closed exits", opened, refused)
	}
}

// exitRefusal decides an exit without taking it.
func exitRefusal(t *testing.T, service *phases.Service, runID, phase, transition string) *toolrejection.ToolReject {
	t.Helper()
	exit, err := service.DecideCoordinatorExit(context.WithoutCancel(t.Context()), phases.CoordinatorExit{RunID: runID, Phase: phase, TransitionID: transition})
	if err == nil {
		exit.Release()
		return nil
	}
	refusal := toolrejection.AsToolReject(err)
	if refusal == nil {
		t.Fatalf("leave %s by %q: %v", phase, transition, err)
	}
	return refusal
}
