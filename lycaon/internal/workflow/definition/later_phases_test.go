package definition_test

import (
	"slices"
	"testing"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func TestLaterPhaseSurfaces(t *testing.T) {
	mixed := workflowdef.Manifest{
		ID:     "mixed",
		Phases: []string{"plan", "draft", "work", "reconcile", "wrap", "done"},
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "plan", CoordinatorSurface: "orchestrate_plan", Next: "draft"},
			{ID: "draft", CoordinatorSurface: "plan_research", Next: "work"},
			{ID: "work", CoordinatorSurface: "implement_investigate", Next: "reconcile"},
			{
				ID:                 "reconcile",
				CoordinatorSurface: "recon_reconcile",
				Next:               "wrap",
				Transitions: []workflowdef.PhaseTransitionDef{
					{ID: "retry", To: "draft"},
					{ID: "finish", To: "wrap"},
				},
			},
			{ID: "wrap", CoordinatorSurface: "implement_synthesis", Next: "done"},
			{ID: "done", Terminal: true},
		},
	}

	cases := []struct {
		phase string
		want  []string
	}{
		{phase: "plan", want: []string{"plan_research", "implement_investigate", "recon_reconcile", "implement_synthesis"}},
		{phase: "draft", want: []string{"implement_investigate", "recon_reconcile", "implement_synthesis"}},
		{phase: "reconcile", want: []string{"implement_synthesis", "plan_research", "implement_investigate"}},
		{phase: "wrap", want: nil},
		{phase: "done", want: nil},
		{phase: "missing", want: nil},
		{phase: "", want: nil},
	}
	for _, tc := range cases {
		got := workflowdef.LaterPhaseSurfaces(mixed, tc.phase, mixed.ID)
		if !slices.Equal(got, tc.want) {
			t.Errorf("LaterPhaseSurfaces(%q) = %v, want %v", tc.phase, got, tc.want)
		}
	}
}
