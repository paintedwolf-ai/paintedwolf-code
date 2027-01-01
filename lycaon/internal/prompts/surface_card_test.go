package prompts_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSurfaceCardTracksRoster(t *testing.T) {
	card := prompts.SurfaceCard{Label: "investigate", Rule: "rule", PublishesText: true}
	all := prompts.SurfaceReach{CommandChanges: true, CommandRuns: true, EveryPath: true}
	for _, tc := range []struct {
		offered  []string
		reach    prompts.SurfaceReach
		edit     bool
		run      bool
		dispatch bool
	}{
		{[]string{"recall"}, all, false, false, false},
		{[]string{"command"}, prompts.SurfaceReach{EveryPath: true}, false, false, false},
		{[]string{"command"}, all, true, true, false},
		{[]string{"command"}, prompts.SurfaceReach{CommandChanges: true, CommandRuns: true}, false, true, false},
		{[]string{"command"}, prompts.SurfaceReach{CommandRuns: true, EveryPath: true}, false, true, false},
		{[]string{"restore_version"}, prompts.SurfaceReach{EveryPath: true}, true, false, false},
		{[]string{"restore_version"}, prompts.SurfaceReach{}, false, false, false},
		{[]string{"task"}, prompts.SurfaceReach{}, false, false, true},
		{[]string{"restore_version", "task"}, all, true, false, true},
		{[]string{"command", "task"}, all, true, true, true},
	} {
		got := prompts.CoordinatorSurfaceCardVars(card, tc.offered, tc.reach)
		if got.MayEdit != tc.edit || got.MayRun != tc.run || got.MayDispatch != tc.dispatch ||
			got.Label != card.Label || got.Rule != card.Rule || !got.PublishesText || len(got.OnlyTools) != 0 {
			t.Errorf("roster %+v produced %+v", tc, got)
		}
	}
}

func TestSurfaceCardParkAndWrapup(t *testing.T) {
	tools := []string{"wait", "worker_cancel", "answer_decision", "update_progress", "ask_user"}
	offered := append([]string{"recall"}, tools...)
	park := prompts.CoordinatorSurfaceCardVars(prompts.SurfaceCard{Label: "waiting on workers"}, offered, prompts.SurfaceReach{})
	if !slices.Equal(park.OnlyTools, tools) || park.MayEdit || park.MayRun || park.MayDispatch {
		t.Fatalf("waiting capabilities = %+v", park)
	}
	wrap := prompts.CoordinatorSurfaceCardVars(prompts.SurfaceCard{Label: "wrapup", Rule: "rule"}, offered, prompts.SurfaceReach{})
	if len(wrap.OnlyTools) != 0 || wrap.MayEdit || wrap.MayRun || wrap.MayDispatch {
		t.Fatalf("wrapup capabilities = %+v", wrap)
	}
}

func TestSurfaceCardWithoutLabelRendersNothing(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	for _, family := range []string{"", "investigate", "orchestrate", "wrapup"} {
		vars := map[string]any{"surface_card_label": "", "execution_mode": family, "card_may_dispatch": true}
		out, err := engine.Render(t.Context(), "partials/coordinator-surface-card.md", vars)
		testutil.FailErr(t, "render unlabeled card", err)
		if strings.TrimSpace(out) != "" {
			t.Fatalf("family %q without a label rendered %q", family, out)
		}
	}
}
