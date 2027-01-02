package phases_test

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

const heldKind = "scan"

// obligationShapes are the ways a phase can end beside an obligation it
// declares and gates on. In all but the first, what ends the phase does not
// show the obligation on its own.
func obligationShapes() map[string]workflowdef.PhaseDef {
	const other = "delegation_closeout_complete"
	held := workflowdef.ObligationGateLeaf(heldKind)
	base := workflowdef.PhaseDef{
		CompleteWhen: vocabulary.CompleteWhenGatesSatisfied,
		Gates:        []string{other, held},
		OnEnter:      workflowdef.PhaseOnEnter{Obligations: []workflowdef.ObligationDef{{Kind: heldKind}}},
		Next:         "done",
	}
	expression, child, review := base, base, base
	expression.CompleteWhen = other
	child.ChildCompleteWhen, child.ChildGates = vocabulary.CompleteWhenGatesSatisfied, []string{other}
	review.ReviewLoop = &workflowdef.ReviewLoopDef{EvidenceKey: "review"}
	review.Gates = []string{"evidence_passed:review", held}
	return map[string]workflowdef.PhaseDef{"gates": base, "expression": expression, "child gates": child, "review loop": review}
}

// An obligation holds the run exactly while it is unsettled, whatever the
// phase's other gates say and however the phase ends. The hold, the
// dispatch guard and the phase's own gates give the same answer, and one that cannot be
// read is never taken as settled.
func TestObligationHoldsWhateverElseThePhaseNeeds(t *testing.T) {
	for name, phase := range obligationShapes() {
		phase.ID = "work"
		manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
			ID: "held", Version: "1.0.0",
			Controls:  workflowdef.ManifestControls{PhaseAdvance: workflowdef.PhaseAdvanceHost},
			PhaseDefs: []workflowdef.PhaseDef{phase, {ID: "done", Terminal: true}},
		})
		h := newTransitionHarness(t, manifest)
		h.mgr.Obligations.Register(&stubWorkflowObligation{})
		phase, _ = manifest.PhaseByID("work")
		held := workflowdef.ObligationGateLeaf(heldKind)
		for _, child := range []bool{false, true} {
			for _, othersMet := range []bool{true, false} {
				for _, state := range []workflowphases.CheckState{workflowphases.CheckMet, workflowphases.CheckOpen, workflowphases.CheckUnknown} {
					t.Run(name, func(t *testing.T) {
						run := h.start(t, transitionRoute{manifest: manifest, phase: phase, child: child}, transitionFault{apply: func(c *transitionCase) {
							for _, gate := range phase.Gates {
								if gate != held && !othersMet {
									c.leaves.unmet[gate] = true
									c.vars = runstate.SetGateSatisfied(c.vars, gate, false)
								}
							}
							switch state {
							case workflowphases.CheckOpen, workflowphases.CheckBlocked:
								c.leaves.unmet[held] = true
							case workflowphases.CheckUnknown:
								c.leaves.failed[held] = errInjectedRead
							case workflowphases.CheckMet:
							}
						}})
						h.requireHold(t, run, phase, state, othersMet)
					})
				}
			}
		}
	}
}

func (h *transitionHarness) requireHold(t *testing.T, run *api.WorkflowRun, phase workflowdef.PhaseDef, state workflowphases.CheckState, othersMet bool) {
	t.Helper()
	checks, err := h.mgr.Phases.ObligationChecks(t.Context(), run)
	testutil.FailErr(t, "evaluate obligations", err)
	if len(checks) != 1 || checks[0].Subject != heldKind || checks[0].State != state {
		t.Fatalf("obligation checks = %+v, want %s %s", checks, heldKind, state)
	}
	holds, err := h.mgr.Obligations.HoldsForRun(t.Context(), run)
	if (err != nil) != (state == workflowphases.CheckUnknown) || (len(holds) > 0) != (state == workflowphases.CheckOpen) {
		t.Fatalf("holds = %+v, %v with the obligation %s", holds, err, state)
	}
	pending, err := h.mgr.Policy.PendingObligations(t.Context(), run.SessionID)
	if (err != nil) != (state == workflowphases.CheckUnknown) || slices.Contains(pending.Kinds, heldKind) != (state == workflowphases.CheckOpen) {
		t.Fatalf("pending = %+v, %v with the obligation %s", pending, err, state)
	}
	_, vars := h.stored(t, run.ID)
	for _, gate := range h.mgr.Phases.PhaseGates(t.Context(), run, phase, vars) {
		want := workflowphases.CheckMet
		if gate.Kind == workflowphases.CheckObligation {
			want = state
		} else if !othersMet {
			want = workflowphases.CheckOpen
		}
		if gate.State != want {
			t.Fatalf("gate %s is %s, want %s", gate.ID, gate.State, want)
		}
	}
}

// The prompt says of each gate what the evaluation says: passed, not passed, or
// not known. An unknown gate still keeps the phase from completing.
func TestPromptShowsWhatTheEvaluationFound(t *testing.T) {
	for key, manifest := range shippedTransitionManifests(t) {
		t.Run(key, func(t *testing.T) {
			h := newTransitionHarness(t, manifest)
			for _, phase := range manifest.PhaseDefs {
				for _, withheld := range phase.Gates {
					for _, fault := range []func(*transitionCase){
						func(*transitionCase) {},
						withholdLeaf(withheld),
						func(c *transitionCase) { c.leaves.failed[withheld] = errInjectedRead },
					} {
						run := h.start(t, transitionRoute{manifest: manifest, phase: phase}, transitionFault{apply: fault})
						h.requirePromptGates(t, manifest, phase, run)
					}
				}
			}
		})
	}
}

func (h *transitionHarness) requirePromptGates(t *testing.T, manifest workflowdef.Manifest, phase workflowdef.PhaseDef, run *api.WorkflowRun) {
	t.Helper()
	_, vars := h.stored(t, run.ID)
	checks := map[string]workflowphases.PhaseGate{}
	for _, gate := range h.mgr.Phases.PhaseGates(t.Context(), run, phase, vars) {
		checks[gate.ID] = gate
	}
	snapshot := h.mgr.Snapshots.Project(context.WithoutCancel(t.Context()), run, manifest, vars)
	found := false
	for _, row := range snapshot.Phases {
		if row.ID != phase.ID {
			continue
		}
		found = true
		if len(row.Gates) != len(phase.Gates) {
			t.Fatalf("%s shows gates %+v, declares %v", phase.ID, row.Gates, phase.Gates)
		}
		seen := map[string]bool{}
		for _, gate := range row.Gates {
			if seen[gate.ID] {
				t.Fatalf("%s showed gate %q more than once: %+v", phase.ID, gate.ID, row.Gates)
			}
			seen[gate.ID] = true
			state := checks[gate.ID].State
			if gate.Satisfied != (state == workflowphases.CheckMet) || gate.Unread != (state == workflowphases.CheckUnknown) {
				t.Fatalf("%s gate %+v, evaluated %s", phase.ID, gate, state)
			}
			if gate.Blocks() != (state != workflowphases.CheckMet && !gate.Dormant) {
				t.Fatalf("%s gate %+v lets the phase complete while %s", phase.ID, gate, state)
			}
			if exit := snapshot.PhaseExit; exit != nil && slices.Contains(exit.OpenGates, gate.ID) && state != workflowphases.CheckOpen {
				t.Fatalf("%s gate %s is called open and was evaluated %s", phase.ID, gate.ID, state)
			}
		}
	}
	if !found {
		t.Fatalf("active phase %s missing from snapshot phases %+v", phase.ID, snapshot.Phases)
	}
}
