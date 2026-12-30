package guidance_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/testutil"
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

// shippedPlanMilestones is the plan pack's declaration for the plan workflow.
func shippedPlanMilestones(t *testing.T) guidance.PlanMilestones {
	t.Helper()
	milestones, err := guidance.PlanMilestonesFor("plan")
	testutil.FailErr(t, "PlanMilestonesFor", err)
	if len(milestones) == 0 {
		t.Fatal("plan workflow declares no milestones")
	}
	return milestones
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
		{"review skipped without review_depth advances to phase 6", planWithApproach, allSkipped, guidance.DispatchSnapshot{}, 6},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := guidance.ComputePlanProgress(t.Context(), milestones, tc.markdown, tc.skipped, tc.snap)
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
	progress, err := guidance.ComputePlanProgress(t.Context(), milestones, planWithApproach, milestones.SkippedPhases(vars), guidance.DispatchFromVars(vars))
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
		progress, err := guidance.ComputePlanProgress(t.Context(), milestones, planPhase0Missing, milestones.SkippedPhases(vars), guidance.DispatchSnapshot{})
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
	progress, err := guidance.ComputePlanProgress(t.Context(), nil, planWithReviewDepth, nil, guidance.DispatchSnapshot{})
	testutil.FailErr(t, "ComputePlanProgress", err)
	if progress.ChecklistHash != "" || progress.NextAction != "" {
		t.Fatalf("undeclared workflow reported plan progress: %+v", progress)
	}
}

func parseChecklistCompletion(t *testing.T, checklist string, wantCount int) []bool {
	t.Helper()
	lines := strings.Split(strings.TrimSpace(checklist), "\n")
	if len(lines) != wantCount {
		t.Fatalf("checklist has %d lines, want %d:\n%s", len(lines), wantCount, checklist)
	}
	done := make([]bool, len(lines))
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "[x] "):
			done[i] = true
		case strings.HasPrefix(line, "[ ] "):
			done[i] = false
		default:
			t.Fatalf("checklist line %d has unexpected checkbox prefix: %q", i, line)
		}
	}
	return done
}

func TestComputePlanProgress_SkippedReviewVsActiveReview(t *testing.T) {
	milestones := shippedPlanMilestones(t)
	researchSkipped := milestones.SkippedPhases(map[string]any{"phase_skipped": map[string]any{"research": true}})
	allSkipped := milestones.SkippedPhases(map[string]any{"phase_skipped": map[string]any{"research": true, "review": true}})

	// Reference handoff progress reached via completed review + critics (unconstrained by phrasing).
	handoffRef, err := guidance.ComputePlanProgress(t.Context(), milestones, planWithReviewDepth, researchSkipped, guidance.DispatchSnapshot{CriticDispatches: 2})
	testutil.FailErr(t, "ComputePlanProgress handoff reference", err)
	if handoffRef.PhaseInferred != 6 {
		t.Fatalf("handoff reference phase = %d want 6", handoffRef.PhaseInferred)
	}

	// Active review: missing review depth halts at milestone 4 with milestone 4 incomplete.
	active, err := guidance.ComputePlanProgress(t.Context(), milestones, planWithApproach, researchSkipped, guidance.DispatchSnapshot{})
	testutil.FailErr(t, "ComputePlanProgress active review", err)
	if active.PhaseInferred != 4 {
		t.Fatalf("active review phase = %d want 4\n%s", active.PhaseInferred, active.ProgressChecklist)
	}
	activeDone := parseChecklistCompletion(t, active.ProgressChecklist, len(milestones))
	if activeDone[4] {
		t.Fatalf("expected milestone 4 incomplete under active review: done=%v", activeDone)
	}
	if active.NextAction == "" || active.NextAction == handoffRef.NextAction {
		t.Fatalf("active review next action = %q, want distinct non-empty action before handoff (%q)", active.NextAction, handoffRef.NextAction)
	}

	// Skipped review: marks milestones 4 and 5 complete and selects the intended handoff milestone action.
	skipped, err := guidance.ComputePlanProgress(t.Context(), milestones, planWithApproach, allSkipped, guidance.DispatchSnapshot{})
	testutil.FailErr(t, "ComputePlanProgress skipped review", err)
	if skipped.PhaseInferred != 6 {
		t.Fatalf("skipped review phase = %d want 6\n%s", skipped.PhaseInferred, skipped.ProgressChecklist)
	}
	skippedDone := parseChecklistCompletion(t, skipped.ProgressChecklist, len(milestones))
	if !skippedDone[4] || !skippedDone[5] {
		t.Fatalf("expected milestones 4 and 5 complete when review skipped: done=%v", skippedDone)
	}
	if skipped.NextAction != handoffRef.NextAction {
		t.Fatalf("skipped review next action = %q, want handoff action %q", skipped.NextAction, handoffRef.NextAction)
	}
}

func TestValidatePlanMilestonesRejectsSkippingRequiredMilestones(t *testing.T) {
	base := shippedPlanMilestones(t)
	for _, requiredID := range []string{"infer", "stub", "expand", "handoff"} {
		t.Run(requiredID, func(t *testing.T) {
			mutated := slices.Clone(base)
			for i := range mutated {
				if mutated[i].ID == requiredID {
					mutated[i].SkippedBy = "review"
				}
			}
			if err := guidance.ValidatePlanMilestones(mutated); err == nil {
				t.Fatalf("ValidatePlanMilestones accepted skipped_by on required milestone %q", requiredID)
			}
		})
	}
}
