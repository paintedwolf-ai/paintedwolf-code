package workflow

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowruntime "github.com/lycaon/lycaon/internal/workflow/runtime"
	"github.com/lycaon/lycaon/pkg/api"
)

// The agent sees a gate as advancing judges it: met, owed, not active yet, or
// not known. A gate that is not known is never named as work owed and never
// passes the phase.
func TestAGateIsShownAsAdvancingJudgesIt(t *testing.T) {
	ctx := t.Context()
	unread := errors.New("store cannot be read")
	for name, tc := range map[string]struct {
		met, applies       bool
		metErr, appliesErr error
		advances, known    bool
		want               inject.WorkflowGateState
	}{
		"met":                  {met: true, applies: true, advances: true, known: true, want: inject.WorkflowGateState{Satisfied: true}},
		"owed":                 {applies: true, known: true},
		"not active":           {known: true, want: inject.WorkflowGateState{Dormant: true}},
		"unread":               {applies: true, metErr: unread, want: inject.WorkflowGateState{Unread: true}},
		"unread activity":      {appliesErr: unread, want: inject.WorkflowGateState{Unread: true}},
		"unread both":          {metErr: unread, appliesErr: unread, want: inject.WorkflowGateState{Unread: true}},
		"met, unread activity": {met: true, appliesErr: unread, want: inject.WorkflowGateState{Unread: true}},
	} {
		t.Run(name, func(t *testing.T) {
			reg := conditions.NewRegistry()
			testutil.FailErr(t, "register gate", reg.RegisterEventScoped("worker_cycle_ready",
				func(conditions.EvalContext) (bool, error) { return tc.met, tc.metErr },
				func(conditions.EvalContext) (bool, error) { return tc.applies, tc.appliesErr }))
			manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
				ID: "gated", Version: "1.0.0",
				PhaseDefs: []workflowdef.PhaseDef{{ID: "work", Gates: []string{"worker_cycle_ready"}, Next: "done"}, {ID: "done", Terminal: true}},
			})
			run := &api.WorkflowRun{ID: "run", SessionID: "sess-1", CurrentPhase: "work", Status: api.WorkflowRunStatusRunning}
			snap, err := (&workflowruntime.Snapshots{Registry: reg}).Project(ctx, run, manifest, nil)
			testutil.FailErr(t, "project run", err)
			tc.want.ID = "worker_cycle_ready"
			if got := snap.Phases[0].Gates; !slices.Equal(got, []inject.WorkflowGateState{tc.want}) {
				t.Fatalf("gate = %+v, want %+v", got, tc.want)
			}
			owed := tc.known && !tc.want.Satisfied && !tc.want.Dormant
			if got := len(snap.PhaseExit.OpenGates) > 0; got != owed {
				t.Errorf("named as owed: %v, want %v", got, owed)
			}
			if got := len(snap.PhaseExit.UnreadGates) > 0; got == tc.known {
				t.Errorf("named as not known: %v, want %v", got, !tc.known)
			}
			frame := inject.CoordinatorTurnFrame{Runtime: snap, RunContext: api.CoordinatorRunContext{
				WorkflowID: "gated", CurrentPhase: "work", RunStatus: string(run.Status)}}
			eval := inject.WorkflowEvaluation(frame)
			if eval.CurrentGatesPassed != tc.advances || (len(eval.FailedLeaves) > 0) != owed {
				t.Errorf("evaluation = %+v, want passed %v and owed %v", eval, tc.advances, owed)
			}
		})
	}
}

// Gates that look at the chat of a run are not judged without it.
func TestAGateIsNotJudgedWithoutTheChatOfItsRun(t *testing.T) {
	ctx := t.Context()
	mgr, _, _, _ := testManager(t)
	unread := errors.New("store cannot be read")
	sessions := &unreadableSessions{SessionLookup: mgr.Policy.Sessions}
	reg := conditions.NewRegistry()
	testutil.FailErr(t, "register gate", reg.Register("worker_cycle_ready", func(conditions.EvalContext) (bool, error) { return true, nil }))
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "gated", Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{ID: "work", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"worker_cycle_ready"}, Next: "done"}, {ID: "done", Terminal: true}},
	})
	run := &api.WorkflowRun{ID: "run", SessionID: "sess-1", CurrentPhase: "work", Status: api.WorkflowRunStatusRunning}
	evaluator := RegistryGateEvaluator{Registry: reg, Sessions: sessions}
	snapshots := &workflowruntime.Snapshots{Registry: reg, Sessions: sessions}
	for name, read := range map[string]func() (bool, error){
		"phase": func() (bool, error) { met, _, err := evaluator.PhaseGateMet(ctx, manifest, run, nil); return met, err },
		"expression": func() (bool, error) {
			met, _, err := evaluator.ExpressionMet(ctx, "worker_cycle_ready", manifest.PhaseDefs[0], run, nil)
			return met, err
		},
		"turn": func() (bool, error) {
			snap, err := snapshots.Project(ctx, run, manifest, nil)
			return err == nil && snap.Phases[0].Gates[0].Satisfied, err
		},
	} {
		sessions.err = unread
		var held *noticeerr.UnreadError
		if met, err := read(); met || !errors.Is(err, unread) || !errors.As(err, &held) {
			t.Errorf("%s: unread chat answered %v, %v", name, met, err)
		}
		sessions.err = nil
		if met, err := read(); err != nil || !met {
			t.Errorf("%s: read chat answered %v, %v", name, met, err)
		}
	}
}
