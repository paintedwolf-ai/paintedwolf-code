package guidance_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

const planPhase0Missing = `---
title: Ship it
research_depth: light
---
## Goal

x

## Assumptions

x
`

const planWithScopeBreaking = planPhase0Missing + `

## Plan implementation scope

**Size:** medium

## Plan breaking changes

none
`

const planWithApproach = planWithScopeBreaking + `

## Approach

Ship incrementally
`

const planWithReviewDepth = planWithApproach + `

## Plan review depth

dual
`

// shippedPlanMilestones is the declaration of the current shipped plan workflow.
func shippedPlanMilestones(t *testing.T) guidance.PlanMilestones {
	t.Helper()
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflowdef.RegistryFromDirs failed", err)
	for _, m := range reg.List() {
		if m.ID == "plan" && !m.Retired {
			return m.PlanMilestones
		}
	}
	t.Fatal("shipped plan workflow not found")
	return nil
}

func TestComputePlanProgress_Phases(t *testing.T) {
	milestones := shippedPlanMilestones(t)
	researchSkipped := milestones.SkippedPhases(map[string]any{"phase_skipped": map[string]any{"research": true}})
	allSkipped := milestones.SkippedPhases(map[string]any{"phase_skipped": map[string]any{"research": true, "review": true}})
	cases := []struct {
		name      string
		markdown  string
		skipped   guidance.SkippedPhases
		snap      guidance.DispatchSnapshot
		wantPhase int
	}{
		{"scope missing phase 0", planPhase0Missing, nil, guidance.DispatchSnapshot{}, 0},
		{"stub valid scope phase 2 research gate", planWithApproach, nil, guidance.DispatchSnapshot{}, 2},
		{"research skipped advances past 2", planWithApproach, researchSkipped, guidance.DispatchSnapshot{}, 4},
		{"research dispatched closes phase 2", planWithApproach, nil, guidance.DispatchSnapshot{ResearchDispatches: 1}, 4},
		{"incomplete stub stays phase 1", planWithScopeBreaking, researchSkipped, guidance.DispatchSnapshot{}, 1},
		{"approach present phase 4", planWithApproach, researchSkipped, guidance.DispatchSnapshot{}, 4},
		{"review depth present phase 5", planWithReviewDepth, researchSkipped, guidance.DispatchSnapshot{}, 5},
		{"critics satisfied phase 6", planWithReviewDepth, researchSkipped, guidance.DispatchSnapshot{CriticDispatches: 2}, 6},
		{"critics skipped phase 6", planWithReviewDepth, allSkipped, guidance.DispatchSnapshot{}, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := guidance.ComputePlanProgress(milestones, tc.markdown, tc.skipped, tc.snap)
			testutil.FailErr(t, "ComputePlanProgress", err)
			if got.PhaseInferred != tc.wantPhase {
				t.Fatalf("phase = %d want %d checklist:\n%s", got.PhaseInferred, tc.wantPhase, got.ProgressChecklist)
			}
			if got.PhaseInferredName != milestones[tc.wantPhase].Label {
				t.Fatalf("name = %q want %q", got.PhaseInferredName, milestones[tc.wantPhase].Label)
			}
			if got.ChecklistHash == "" || strings.Count(got.ProgressChecklist, "\n")+1 != len(milestones) {
				t.Fatalf("checklist does not list every declared milestone:\n%s", got.ProgressChecklist)
			}
			if got.NextAction == "" || strings.Contains(got.NextAction, "{{") {
				t.Fatalf("next action was not rendered from declared copy: %q", got.NextAction)
			}
		})
	}
}

func TestComputePlanProgress_FromVars(t *testing.T) {
	milestones := shippedPlanMilestones(t)
	vars := map[string]any{"phase_skipped": map[string]any{"research": true}}
	progress, err := guidance.ComputePlanProgress(milestones, planWithApproach, milestones.SkippedPhases(vars), guidance.DispatchFromVars(vars))
	testutil.FailErr(t, "ComputePlanProgress", err)
	if progress.PhaseInferred != 4 {
		t.Fatalf("phase = %d want 4 (review depth missing)", progress.PhaseInferred)
	}
	if len(progress.SkippedPhases) == 0 || progress.SkippedPhases[0] != "2" {
		t.Fatalf("skipped = %v", progress.SkippedPhases)
	}
}

// A declared skip phase's marker checks off exactly the milestones that name it.
func TestPlanSkipMarkersCheckOffTheirDeclaredMilestones(t *testing.T) {
	milestones := shippedPlanMilestones(t)
	for _, m := range milestones {
		if m.SkippedBy == "" {
			continue
		}
		vars := map[string]any{"phase_skipped": map[string]any{m.SkippedBy: true}}
		progress, err := guidance.ComputePlanProgress(milestones, planPhase0Missing, milestones.SkippedPhases(vars), guidance.DispatchSnapshot{})
		testutil.FailErr(t, "ComputePlanProgress", err)
		var want []string
		for i, other := range milestones {
			if other.SkippedBy == m.SkippedBy {
				want = append(want, strconv.Itoa(i))
			}
		}
		if !slices.Equal(progress.SkippedPhases, want) {
			t.Fatalf("skipping %s: skipped milestones = %v want %v", m.SkippedBy, progress.SkippedPhases, want)
		}
	}
}

func TestComputePlanProgressWithoutDeclarationIsEmpty(t *testing.T) {
	progress, err := guidance.ComputePlanProgress(nil, planWithReviewDepth, nil, guidance.DispatchSnapshot{})
	testutil.FailErr(t, "ComputePlanProgress", err)
	if progress.ChecklistHash != "" || progress.NextAction != "" {
		t.Fatalf("undeclared workflow reported plan progress: %+v", progress)
	}
}
