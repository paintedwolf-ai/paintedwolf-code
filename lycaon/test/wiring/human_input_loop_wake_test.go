package wiring

import (
	"context"
	"fmt"
	"maps"
	"sort"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/scaffoldvars"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// startableShippedManifests returns every bundled manifest and every bundled
// template expanded and resolved against them, keyed id@version.
func startableShippedManifests(t *testing.T) map[string]workflowdef.Manifest {
	t.Helper()
	bundled, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflowdef.RegistryFromDirs", err)
	out := bundled.All()
	templates, err := workflowcomposition.LoadTemplatesEffective(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load workflow templates", err)
	for id, tpl := range templates {
		yaml, err := tpl.Expand(map[string]any{"workflow_id": "wiring-" + id, "question": "Which API surface?"})
		testutil.FailErr(t, "expand template "+id, err)
		raw, err := workflowdef.ParseManifestYAML(yaml)
		testutil.FailErr(t, "parse template "+id, err)
		catalog := maps.Clone(bundled.All())
		catalog[raw.ID+"@"+raw.Version] = raw
		resolved, err := workflowdef.ResolveManifestChain(raw, catalog)
		testutil.FailErr(t, "resolve template "+id, err)
		out[resolved.ID+"@"+resolved.Version] = resolved
	}
	return out
}

// A run parked on a human-input phase refuses every coordinator loop wake, for
// every human-input phase of every shipped workflow and template.
func TestHumanInputScaffoldDeniesCoordinatorLoop(t *testing.T) {
	h := BuildForTest(t)
	all := startableShippedManifests(t)
	keys := make([]string, 0, len(all))
	for key, m := range all {
		// Seed existing-run scenarios for archived definitions.
		m.Retired = false
		h.RegisterManifest(m)
		keys = append(keys, key)
	}
	sort.Strings(keys)
	ctx := h.OwnerCtx(t, context.Background())
	cells := 0
	for _, key := range keys {
		m := all[key]
		for _, phase := range m.PhaseDefs {
			if phase.OnEnter.RequestUserFeedback == nil {
				continue
			}
			cells++
			t.Run(key+"/"+phase.ID, func(t *testing.T) {
				dir := h.ProjectDir(t, fmt.Sprintf("human-input-%d", cells))
				sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{Posture: wire.SessionPostureSpec}, dir)
				testutil.FailErr(t, "create session", err)
				_, err = h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{WorkflowID: m.ID, WorkflowVersion: m.Version, Request: "Plan the change"})
				testutil.FailErr(t, "start "+key, err)
				// A human start wakes the initial phase; an executing turn refuses
				// every wake as busy, so the parked state is set once it settles.
				WaitForSessionIdleGate(t, h, ctx, sess.ID)
				run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
				testutil.FailErr(t, "active run", err)
				if run == nil {
					t.Fatal("no active run after the initial wake settled")
				}
				run.CurrentPhase = phase.ID
				run.Status = wire.WorkflowRunStatusRunning
				vars, err := workflowphases.ApplyPhaseOnEnter(ctx, workflowphases.PhaseEnterRequest{
					Sessions: h.Store.Sessions, SessionID: sess.ID, Manifest: m, PhaseID: phase.ID,
				})
				testutil.FailErr(t, "ApplyPhaseOnEnter", err)
				testutil.FailErr(t, "CommitState", runstatetest.SaveVars(ctx, h.Workflows.Manager.Store, run, dir, vars))
				if !scaffoldvars.HasPendingUserInput(vars) {
					t.Fatal("expected pending user input scaffold")
				}
				ticket := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(ctx, sess.ID, anchor.LegFinished, anchor.LegFinished, "leg-"+phase.ID, anchor.Envelope{})
				wake, err := ticket.Await(t.Context())
				testutil.FailErr(t, "await leg wake", err)
				if wake.State != wire.WakeStateHeld || wake.Reason != wire.WakeReasonPendingUserInput {
					t.Fatalf("loop wake during human input phase %q = %+v, want held for pending user input", phase.ID, wake)
				}
			})
		}
	}
	if cells == 0 {
		t.Fatal("no shipped workflow or template declares a human-input phase")
	}
}
